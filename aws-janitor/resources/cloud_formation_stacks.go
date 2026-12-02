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

package resources

import (
	"context"
	"fmt"
	"strings"
	"time"

	aws2 "github.com/aws/aws-sdk-go-v2/aws"
	cfv2 "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfv2types "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"

	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
)

type cloudFormationClient interface {
	cfv2.ListStacksAPIClient
	cfv2.DescribeStacksAPIClient
	UpdateTerminationProtection(context.Context, *cfv2.UpdateTerminationProtectionInput, ...func(*cfv2.Options)) (*cfv2.UpdateTerminationProtectionOutput, error)
	DeleteStack(context.Context, *cfv2.DeleteStackInput, ...func(*cfv2.Options)) (*cfv2.DeleteStackOutput, error)
}

// Cloud Formation Stacks
type CloudFormationStacks struct{}

func describeCloudFormationStack(svc cfv2.DescribeStacksAPIClient, stackID string) (*cfv2types.Stack, error) {
	var stacks []cfv2types.Stack
	err := DescribeStacksPages(svc, &cfv2.DescribeStacksInput{StackName: &stackID},
		func(page *cfv2.DescribeStacksOutput, _ bool) bool {
			stacks = append(stacks, page.Stacks...)
			return true
		})
	if err != nil {
		return nil, err
	}
	if len(stacks) != 1 {
		return nil, fmt.Errorf("expected DescribeStacks to return one stack for %q, got %d", stackID, len(stacks))
	}
	if id := aws2.ToString(stacks[0].StackId); id != stackID {
		return nil, fmt.Errorf("unexpected stack id in DescribeStacks output: %q, expected %q", id, stackID)
	}
	return &stacks[0], nil
}

func (CloudFormationStacks) MarkAndSweep(opts Options, set *Set) error {
	svc := cfv2.NewFromConfig(*opts.Config, func(opt *cfv2.Options) {
		opt.Region = opts.Region
	})
	return markAndSweepCloudFormationStacks(svc, opts, set)
}

//nolint:gocognit // Just over the complexity threshold and splitting would make it less readable
func markAndSweepCloudFormationStacks(svc cloudFormationClient, opts Options, set *Set) error {
	logger := logrus.WithField("options", opts)
	var toDelete []*cloudFormationStack // Paged call, defer deletion until we have the whole list.

	pageFunc := func(page *cfv2.ListStacksOutput, _ bool) bool {
		for _, stack := range page.StackSummaries {
			// Do not delete stacks that are already deleted or are being
			// deleted.
			switch stack.StackStatus {
			case cfv2types.StackStatusDeleteComplete,
				cfv2types.StackStatusDeleteInProgress:
				continue
			}
			o := &cloudFormationStack{
				arn:  *stack.StackId,
				name: *stack.StackName,
			}
			// Don't delete stacksets, this a cloudformation stack deployed from the Management Account
			if strings.HasPrefix(*stack.StackName, "StackSet-") {
				continue
			}
			describeOutput, err := describeCloudFormationStack(svc, o.arn)
			if err != nil {
				logger.Warningf("%s: failed to describe stack: %v", o.ARN(), err)
				continue
			}
			o.terminationProtected = aws2.ToBool(describeOutput.EnableTerminationProtection)
			if o.terminationProtected {
				if !opts.DisableCloudFormationTerminationProtection {
					logger.Infof("%s: skipping stack with termination protection enabled", o.ARN())
					continue
				}
				if aws2.ToString(describeOutput.ParentId) != "" {
					logger.Infof("%s: skipping protected nested stack; termination protection must be disabled on the root stack", o.ARN())
					continue
				}
			}
			tags := make(Tags)
			for _, tag := range describeOutput.Tags {
				tags.Add(tag.Key, tag.Value)
			}
			if !set.Mark(opts, o, stack.CreationTime, tags) {
				continue
			}

			if o.terminationProtected {
				logger.Warningf("%s: disabling termination protection before deletion", o.ARN())
			}
			logger.Warningf("%s: deleting %T: %s", o.ARN(), o, o.name)
			if !opts.DryRun {
				toDelete = append(toDelete, o)
			}
		}
		return true
	}

	if err := ListStacksPages(svc, &cfv2.ListStacksInput{}, pageFunc); err != nil {
		return err
	}

	for _, o := range toDelete {
		if err := o.delete(svc); err != nil {
			logger.Warningf("%s: delete failed: %v", o.ARN(), err)
		}
	}
	return nil
}

func (CloudFormationStacks) ListAll(opts Options) (*Set, error) {
	svc := cfv2.NewFromConfig(*opts.Config, func(opt *cfv2.Options) {
		opt.Region = opts.Region
	})
	set := NewSet(0)
	inp := &cfv2.ListStacksInput{}

	err := ListStacksPages(svc, inp, func(stacks *cfv2.ListStacksOutput, _ bool) bool {
		now := time.Now()
		for _, stack := range stacks.StackSummaries {
			arn := cloudFormationStack{
				arn:  *stack.StackId,
				name: *stack.StackName,
			}.ARN()
			set.firstSeen[arn] = now
		}

		return true
	})

	return set, errors.Wrapf(err, "couldn't describe cloud formation stacks for %q in %q", opts.Account, opts.Region)
}

func ListStacksPages(svc cfv2.ListStacksAPIClient, input *cfv2.ListStacksInput, pageFunc func(stacks *cfv2.ListStacksOutput, _ bool) bool) error {
	paginator := cfv2.NewListStacksPaginator(svc, input)

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(context.TODO())
		if err != nil {
			logrus.Warningf("failed to get page, %v", err)
		} else {
			pageFunc(page, false)
		}
	}
	return nil
}

func DescribeStacksPages(svc cfv2.DescribeStacksAPIClient, input *cfv2.DescribeStacksInput, pageFunc func(page *cfv2.DescribeStacksOutput, _ bool) bool) error {
	paginator := cfv2.NewDescribeStacksPaginator(svc, input)

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(context.TODO())
		if err != nil {
			return err
		}
		pageFunc(page, false)
	}
	return nil
}

type cloudFormationStack struct {
	arn                  string
	name                 string
	terminationProtected bool
}

func (p cloudFormationStack) ARN() string {
	return p.arn
}

func (p cloudFormationStack) ResourceKey() string {
	return p.ARN()
}

func (p cloudFormationStack) delete(svc cloudFormationClient) error {
	if p.terminationProtected {
		_, err := svc.UpdateTerminationProtection(context.TODO(), &cfv2.UpdateTerminationProtectionInput{
			StackName:                   &p.arn,
			EnableTerminationProtection: aws2.Bool(false),
		})
		if err != nil {
			return errors.Wrap(err, "failed to disable termination protection")
		}
	}
	input := &cfv2.DeleteStackInput{StackName: &p.name}
	if _, err := svc.DeleteStack(context.TODO(), input); err != nil {
		return err
	}
	return nil
}
