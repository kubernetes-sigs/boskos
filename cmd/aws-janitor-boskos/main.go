/*
Copyright 2019 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	configv2 "github.com/aws/aws-sdk-go-v2/config"
	credentialsv2 "github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"

	"sigs.k8s.io/prow/pkg/config"
	prowflagutil "sigs.k8s.io/prow/pkg/flagutil"
	"sigs.k8s.io/prow/pkg/logrusutil"
	prowmetrics "sigs.k8s.io/prow/pkg/metrics"

	"sigs.k8s.io/boskos/aws-janitor/account"
	"sigs.k8s.io/boskos/aws-janitor/regions"
	"sigs.k8s.io/boskos/aws-janitor/resources"
	"sigs.k8s.io/boskos/client"
	"sigs.k8s.io/boskos/common"
	awsboskos "sigs.k8s.io/boskos/common/aws"
)

var (
	boskosURL                  = flag.String("boskos-url", "http://boskos", "Boskos URL")
	rTypes                     common.CommaSeparatedStrings
	username                   = flag.String("username", "", "Username used to access the Boskos server")
	passwordFile               = flag.String("password-file", "", "The path to password file used to access the Boskos server")
	region                     = flag.String("region", "", "The region to clean (otherwise defaults to all regions)")
	sweepCount                 = flag.Int("sweep-count", 5, "Number of times to sweep the resources")
	sweepSleep                 = flag.String("sweep-sleep", "30s", "The duration to pause between sweeps")
	sweepSleepDuration         time.Duration
	logLevel                   = flag.String("log-level", "info", fmt.Sprintf("Log level is one of %v.", logrus.AllLevels))
	dryRun                     = flag.Bool("dry-run", false, "If set, don't delete any resources, only log what would be done")
	ttlTagKey                  = flag.String("ttl-tag-key", "", "If set, allow resources to use a tag with this key to override TTL")
	enableTargetGroupClean     = flag.Bool("enable-target-group-clean", false, "If true, clean target groups.")
	enableKeyPairsClean        = flag.Bool("enable-key-pairs-clean", false, "If true, clean key pairs.")
	enableVPCEndpointsClean    = flag.Bool("enable-vpc-endpoints-clean", false, "If true, clean vpc endpoints.")
	skipRoute53ManagementCheck = flag.Bool("skip-route53-management-check", false, "If true, skip managed zone check and managed resource name check.")
	enableDNSZoneClean         = flag.Bool("enable-dns-zone-clean", false, "If true, clean DNS zones.")
	enableS3BucketsClean       = flag.Bool("enable-s3-buckets-clean", false, "If true, clean S3 buckets.")
	enableS3FilesClean         = flag.Bool("enable-s3-files-clean", false, "If true, clean S3 Files file systems.")

	disableCloudFormationTerminationProtection = flag.Bool("disable-cloudformation-termination-protection", false, "If true, disable termination protection before deleting CloudFormation stacks.")

	excludeTags                common.CommaSeparatedStrings
	includeTags                common.CommaSeparatedStrings
	skipResourceRecordSetTypes common.CommaSeparatedStrings
	cleanEcrRepositories       common.CommaSeparatedStrings

	excludeTM resources.TagMatcher
	includeTM resources.TagMatcher

	instrumentationOptions prowflagutil.InstrumentationOptions

	cleaningTimeHistogram = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:        "aws_janitor_boskos_cleaning_time_seconds",
		ConstLabels: prometheus.Labels{},
		Buckets:     prometheus.ExponentialBuckets(1, 1.4, 30),
	}, []string{"resource_type", "status"})

	sweepsGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name:        "aws_janitor_boskos_sweeps",
		ConstLabels: prometheus.Labels{},
	}, []string{"resource_type"})
)

const (
	sleepTime = time.Minute
)

func init() {
	flag.Var(&rTypes, "resource-type", "comma-separated list of resources need to be cleaned up")
	flag.Var(&excludeTags, "exclude-tags",
		"Resources with any of these tags will not be managed by the janitor. Given as a comma-separated list of tags in key[=value] format; excluding the value will match any tag with that key. Keys can be repeated.")
	flag.Var(&includeTags, "include-tags",
		"Resources must include all of these tags in order to be managed by the janitor. Given as a comma-separated list of tags in key[=value] format; excluding the value will match any tag with that key. Keys can be repeated.")
	flag.Var(&skipResourceRecordSetTypes, "skip-resource-record-set-types", "A list of resource record types which should not be deleted, splitted using comma.")
	flag.Var(&cleanEcrRepositories, "clean-ecr-repositories", "Comma-separated list of ECR repositories for which to clean images.")

	prometheus.MustRegister(cleaningTimeHistogram)
	prometheus.MustRegister(sweepsGauge)
}

func main() {
	logrusutil.ComponentInit()
	for _, o := range []prowflagutil.OptionGroup{&instrumentationOptions} {
		o.AddFlags(flag.CommandLine)
	}
	flag.Parse()

	level, err := logrus.ParseLevel(*logLevel)
	if err != nil {
		logrus.WithError(err).Fatal("invalid log level specified")
	}
	logrus.SetLevel(level)

	for _, o := range []prowflagutil.OptionGroup{&instrumentationOptions} {
		if err := o.Validate(false); err != nil {
			logrus.Fatalf("Invalid options: %v", err)
		}
	}
	prowmetrics.ExposeMetrics("aws-janitor-boskos", config.PushGateway{}, instrumentationOptions.MetricsPort)

	if d, err := time.ParseDuration(*sweepSleep); err != nil {
		sweepSleepDuration = time.Second * 30
	} else {
		sweepSleepDuration = d
	}

	if len(rTypes) == 0 {
		logrus.Info("--resource-type is empty! Setting it to default: aws-account")
		rTypes = []string{"aws-account"}
	}

	excludeTM, err = resources.TagMatcherForTags(excludeTags)
	if err != nil {
		logrus.Fatalf("Error parsing --exclude-tags: %v", err)
	}
	includeTM, err = resources.TagMatcherForTags(includeTags)
	if err != nil {
		logrus.Fatalf("Error parsing --include-tags: %v", err)
	}

	boskos, err := client.NewClient("AWSJanitor", *boskosURL, *username, *passwordFile)
	if err != nil {
		logrus.WithError(err).Fatal("unable to create a Boskos client")
	}
	if err := run(boskos); err != nil {
		logrus.WithError(err).Error("Janitor failure")
	}
}

func run(boskos *client.Client) error {
	for {
		for _, resourceType := range rTypes {
			if res, err := boskos.Acquire(resourceType, common.Dirty, common.Cleaning); errors.Cause(err) == client.ErrNotFound {
				logrus.Info("no resource acquired. Sleeping.")
				time.Sleep(sleepTime)
				continue
			} else if err != nil {
				return errors.Wrap(err, "Couldn't retrieve resources from Boskos")
			} else {
				startProcess := time.Now()
				logrus.WithField("name", res.Name).Info("Acquired resource")
				if err := cleanResource(res); err != nil {
					collectMetric(startProcess, res.Name, "failed-clean")
					return errors.Wrapf(err, "Couldn't clean resource %q", res.Name)
				}
				if err := boskos.ReleaseOne(res.Name, common.Free); err != nil {
					collectMetric(startProcess, res.Name, "failed-release")
					return errors.Wrapf(err, "Failed to release resoures %q", res.Name)
				}
				collectMetric(startProcess, res.Name, "released")
				logrus.WithField("name", res.Name).Info("Released resource")
			}
		}
	}
}

func cleanResource(res *common.Resource) error {
	val, err := awsboskos.GetAWSCreds(res)
	if err != nil {
		return errors.Wrapf(err, "Couldn't get AWS creds from %q", res.Name)
	}
	creds := credentialsv2.StaticCredentialsProvider{
		Value: val,
	}
	config, err := configv2.LoadDefaultConfig(context.TODO(),
		configv2.WithCredentialsProvider(creds),
	)
	if err != nil {
		return errors.Wrapf(err, "Failed to load default config")
	}
	acct, err := account.GetAccount(config, regions.Default)
	if err != nil {
		return errors.Wrap(err, "Failed retrieving account")
	}
	skipResourceRecordSetTypesSet := map[string]bool{}
	// A HostedZone must contain at least one NS record for the zone itself.
	// A HostedZone must contain exactly one SOA record.
	// Thus, by default, we should not delete record set with type 'NS' or 'SOA'.
	if len(skipResourceRecordSetTypes) == 0 {
		err := skipResourceRecordSetTypes.Set("SOA,NS")
		if err != nil {
			logrus.Fatalf("Error setting --skip-resource-record-set-types: %v", err)
		}
	}
	for _, resourceRecordType := range skipResourceRecordSetTypes {
		skipResourceRecordSetTypesSet[resourceRecordType] = true
	}
	opts := resources.Options{
		Config:                     &config,
		Account:                    acct,
		DryRun:                     *dryRun,
		ExcludeTags:                excludeTM,
		IncludeTags:                includeTM,
		TTLTagKey:                  *ttlTagKey,
		EnableTargetGroupClean:     *enableTargetGroupClean,
		EnableKeyPairsClean:        *enableKeyPairsClean,
		EnableVPCEndpointsClean:    *enableVPCEndpointsClean,
		SkipRoute53ManagementCheck: *skipRoute53ManagementCheck,
		EnableDNSZoneClean:         *enableDNSZoneClean,
		EnableS3BucketsClean:       *enableS3BucketsClean,
		EnableS3FilesClean:         *enableS3FilesClean,
		CleanEcrRepositories:       cleanEcrRepositories,
		SkipResourceRecordSetTypes: skipResourceRecordSetTypesSet,

		DisableCloudFormationTerminationProtection: *disableCloudFormationTerminationProtection,
	}

	logrus.WithField("name", res.Name).Info("beginning cleaning")
	start := time.Now()

	for i := 0; i < *sweepCount; i++ {
		if err := resources.CleanAll(opts, *region); err != nil {
			if i == *sweepCount-1 {
				logrus.WithError(err).Warningf("Failed to clean resource %q", res.Name)
			}
		}
		if i < *sweepCount-1 {
			time.Sleep(sweepSleepDuration)
		}
	}

	sweepsGauge.WithLabelValues(res.Name).Set(float64(*sweepCount))
	collectMetric(start, res.Name, "clean")
	logrus.WithFields(logrus.Fields{"name": res.Name, "duration": time.Since(start).Seconds(), "sweeps": *sweepCount}).Info("Finished cleaning")
	return nil
}

func collectMetric(startTime time.Time, rType, status string) {
	duration := time.Since(startTime).Seconds()
	cleaningTimeHistogram.WithLabelValues(rType, status).Observe(duration)
}
