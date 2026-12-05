/*
Copyright The Kubernetes Authors.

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

package gangway

import "testing"

func TestPullValidate(t *testing.T) {
	testCases := []struct {
		sha     string
		wantErr bool
	}{
		{sha: "458b96a96a74689447530035f5a71c426bacb505"},
		{sha: "0f9c2e5b8a7d6c4b3a291807f6e5d4c3b2a1908f7e6d5c4b3a2918070f6e5d4c"},
		{sha: "", wantErr: true},
		{sha: "458b96a", wantErr: true},
		{sha: "458b96a96a74689447530035f5a71c426bacb50", wantErr: true},
		{sha: "458B96A96A74689447530035F5A71C426BACB505", wantErr: true},
		{sha: "458b96a96a74689447530035f5a71c426bacb5050f9c2e5b", wantErr: true},
		{sha: "0f9c2e5b8a7d6c4b3a291807f6e5d4c3b2a1908f7e6d5c4b3a2918070f6e5d4", wantErr: true},
		{sha: "0f9c2e5b8a7d6c4b3a291807f6e5d4c3b2a1908f7e6d5c4b3a2918070f6e5d4c0", wantErr: true},
	}
	for _, tc := range testCases {
		pull := &Pull{Number: 1, Sha: tc.sha}
		if err := pull.Validate(); (err != nil) != tc.wantErr {
			t.Errorf("Validate() with SHA %q: got error %v, want error %t", tc.sha, err, tc.wantErr)
		}
	}
}
