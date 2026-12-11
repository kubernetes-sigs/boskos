#!/usr/bin/env python3

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import datetime
import json
import subprocess
import types
import unittest
from unittest import mock

import gcp_janitor

PREFIX = 'gcsfuse-profiles-ac-'


class CleanGCSBucketsTest(unittest.TestCase):

    def setUp(self):
        gcp_janitor.ARGS = types.SimpleNamespace(dryrun=False, verbose=False)
        self.age = datetime.datetime(2026, 12, 11, 12, 0, 0)

    @mock.patch.object(gcp_janitor.subprocess, 'check_call')
    @mock.patch.object(gcp_janitor.subprocess, 'check_output')
    @mock.patch.object(gcp_janitor, 'api_enabled', return_value=True)
    def test_clean_anywhere_cache_gcs_buckets(self, _mock_api, mock_out, mock_call):
        buckets = [
            {'name': 'other-bucket', 'creation_time': '2026-12-10T00:00:00Z'},
            {'name': PREFIX + 'young', 'creation_time': '2026-12-11T13:00:00Z'},
            {'name': PREFIX + 'running', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': PREFIX + 'paused', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': PREFIX + 'creating', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': PREFIX + 'disabled', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': PREFIX + 'zb', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': PREFIX + 'empty', 'creation_time': '2026-12-11T06:00:00Z'},
        ]
        caches_by_bucket = {
            'gs://' + PREFIX + 'running': [{'id': PREFIX + 'running/us-central1-a', 'state': 'RUNNING'}],
            'gs://' + PREFIX + 'paused': [{'anywhere_cache_id': 'us-central1-b', 'state': 'PAUSED'}],
            'gs://' + PREFIX + 'creating': [{'id': PREFIX + 'creating/us-central1-a', 'state': 'CREATING'}],
            'gs://' + PREFIX + 'disabled': [{'id': PREFIX + 'disabled/us-central1-a', 'state': 'DISABLED'}],
            'gs://' + PREFIX + 'empty': [],
        }

        def fake_output(cmd):
            if cmd[:5] == ['gcloud', 'storage', 'buckets', 'list', 'gs://' + PREFIX + '*']:
                return json.dumps(buckets).encode()
            if cmd[:5] == ['gcloud', 'storage', 'buckets', 'anywhere-caches', 'list']:
                if cmd[5] == 'gs://' + PREFIX + 'zb':
                    raise subprocess.CalledProcessError(1, cmd)
                return json.dumps(caches_by_bucket[cmd[5]]).encode()
            raise AssertionError('unexpected command: %r' % cmd)

        mock_out.side_effect = fake_output

        gcp_janitor.clean_anywhere_cache_gcs_buckets('proj', self.age, skip_age_check=False, bucket_prefix=PREFIX)

        self.assertEqual(mock_call.call_args_list, [
            mock.call([
                'gcloud', 'storage', 'buckets', 'anywhere-caches', 'disable',
                PREFIX + 'running/us-central1-a', '--project=proj',
            ]),
            mock.call([
                'gcloud', 'storage', 'buckets', 'anywhere-caches', 'disable',
                PREFIX + 'paused/us-central1-b', '--project=proj',
            ]),
            mock.call([
                'gcloud', 'storage', 'rm', '-r',
                'gs://' + PREFIX + 'zb', '--project=proj', '--quiet',
            ]),
            mock.call([
                'gcloud', 'storage', 'rm', '-r',
                'gs://' + PREFIX + 'empty', '--project=proj', '--quiet',
            ]),
        ])

    @mock.patch.object(gcp_janitor.subprocess, 'check_call')
    @mock.patch.object(gcp_janitor.subprocess, 'check_output')
    @mock.patch.object(gcp_janitor, 'api_enabled', return_value=True)
    def test_dryrun_and_skip_age_check(self, _mock_api, mock_out, mock_call):
        gcp_janitor.ARGS = types.SimpleNamespace(dryrun=True, verbose=False)
        mock_out.side_effect = [
            json.dumps([{'name': PREFIX + 'young', 'creation_time': '2026-12-11T13:00:00Z'}]).encode(),
            b'\n',
        ]
        gcp_janitor.clean_anywhere_cache_gcs_buckets('proj', self.age, skip_age_check=True, bucket_prefix=PREFIX)
        mock_call.assert_not_called()

    @mock.patch.object(gcp_janitor.subprocess, 'check_output')
    @mock.patch.object(gcp_janitor, 'api_enabled', return_value=False)
    def test_storage_api_disabled(self, _mock_api, mock_out):
        gcp_janitor.clean_anywhere_cache_gcs_buckets('proj', self.age, skip_age_check=False, bucket_prefix=PREFIX)
        mock_out.assert_not_called()


if __name__ == '__main__':
    unittest.main()
