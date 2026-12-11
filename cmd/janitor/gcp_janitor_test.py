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


class CleanGCSBucketsTest(unittest.TestCase):

    def setUp(self):
        gcp_janitor.ARGS = types.SimpleNamespace(dryrun=False, verbose=False)
        self.age = datetime.datetime(2026, 12, 11, 12, 0, 0)

    @mock.patch.object(gcp_janitor.subprocess, 'check_call')
    @mock.patch.object(gcp_janitor.subprocess, 'check_output')
    @mock.patch.object(gcp_janitor, 'api_enabled', return_value=True)
    def test_clean_gcs_buckets(self, _mock_api, mock_out, mock_call):
        buckets = [
            {'name': 'artifacts.proj.appspot.com', 'creation_time': '2026-12-10T00:00:00Z'},
            {'name': 'proj_cloudbuild', 'creation_time': '2026-12-10T00:00:00Z'},
            {'name': 'gcr.proj', 'creation_time': '2026-12-10T00:00:00Z'},
            {'name': 'young-bucket', 'creation_time': '2026-12-11T13:00:00Z'},
            {'name': 'running-ac-bkt', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': 'paused-ac-bkt', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': 'creating-ac-bkt', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': 'disabled-ac-bkt', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': 'zb-bkt', 'creation_time': '2026-12-11T06:00:00Z'},
            {'name': 'empty-ac-bkt', 'creation_time': '2026-12-11T06:00:00Z'},
        ]
        caches_by_bucket = {
            'gs://running-ac-bkt': [{'id': 'running-ac-bkt/us-central1-a', 'state': 'RUNNING'}],
            'gs://paused-ac-bkt': [{'anywhere_cache_id': 'us-central1-b', 'state': 'PAUSED'}],
            'gs://creating-ac-bkt': [{'id': 'creating-ac-bkt/us-central1-a', 'state': 'CREATING'}],
            'gs://disabled-ac-bkt': [{'id': 'disabled-ac-bkt/us-central1-a', 'state': 'DISABLED'}],
            'gs://empty-ac-bkt': [],
        }

        def fake_output(cmd):
            if cmd[:4] == ['gcloud', 'storage', 'buckets', 'list']:
                return json.dumps(buckets).encode()
            if cmd[:5] == ['gcloud', 'storage', 'buckets', 'anywhere-caches', 'list']:
                if cmd[5] == 'gs://zb-bkt':
                    raise subprocess.CalledProcessError(1, cmd)
                return json.dumps(caches_by_bucket[cmd[5]]).encode()
            raise AssertionError('unexpected command: %r' % cmd)

        mock_out.side_effect = fake_output

        gcp_janitor.clean_gcs_buckets('proj', self.age, skip_age_check=False)

        self.assertEqual(mock_call.call_args_list, [
            mock.call([
                'gcloud', 'storage', 'buckets', 'anywhere-caches', 'disable',
                'running-ac-bkt/us-central1-a', '--project=proj',
            ]),
            mock.call([
                'gcloud', 'storage', 'buckets', 'anywhere-caches', 'disable',
                'paused-ac-bkt/us-central1-b', '--project=proj',
            ]),
            mock.call([
                'gcloud', 'storage', 'rm', '-r',
                'gs://zb-bkt', '--project=proj', '--quiet',
            ]),
            mock.call([
                'gcloud', 'storage', 'rm', '-r',
                'gs://empty-ac-bkt', '--project=proj', '--quiet',
            ]),
        ])

    @mock.patch.object(gcp_janitor.subprocess, 'check_call')
    @mock.patch.object(gcp_janitor.subprocess, 'check_output')
    @mock.patch.object(gcp_janitor, 'api_enabled', return_value=True)
    def test_dryrun_and_skip_age_check(self, _mock_api, mock_out, mock_call):
        gcp_janitor.ARGS = types.SimpleNamespace(dryrun=True, verbose=False)
        mock_out.side_effect = [
            json.dumps([{'name': 'young-bucket', 'creation_time': '2026-12-11T13:00:00Z'}]).encode(),
            b'\n',
        ]
        gcp_janitor.clean_gcs_buckets('proj', self.age, skip_age_check=True)
        mock_call.assert_not_called()

    @mock.patch.object(gcp_janitor.subprocess, 'check_output')
    @mock.patch.object(gcp_janitor, 'api_enabled', return_value=False)
    def test_storage_api_disabled(self, _mock_api, mock_out):
        gcp_janitor.clean_gcs_buckets('proj', self.age, skip_age_check=False)
        mock_out.assert_not_called()


if __name__ == '__main__':
    unittest.main()
