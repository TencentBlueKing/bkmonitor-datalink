// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cli

import (
	"os"
	"strings"
	"testing"
	"time"
)

// A login says whether it created its profile or updated one already there, and shows the start of its session id
// alone; a profile listing shows only that start too. A login's output is what a person pastes on.
func TestALoginSaysHowItKeptItsProfileAndShowsTheStartOfItsSessionAlone(t *testing.T) {
	a := newDeployment(t, "session-0123456789abcdef")
	store := Store{t.TempDir()}
	client := a.server.Client()
	code, result, out, _ := run(t, store, client, bundle(a.profile), "auth", "login")
	session := objectField(result, "session")
	if code != 0 || session["profile_action"] != "created" || session["session_id_prefix"] != "sessio" {
		t.Fatalf("the first login: %d %s, want the profile created and the session's start", code, out)
	}
	if _, shown := session["session_id"]; shown || strings.Contains(out, "session-0123456789abcdef") {
		t.Fatalf("the first login shows the whole session id: %s", out)
	}
	a.profile.ExpiresAt = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	code, result, out, _ = run(t, store, client, bundle(a.profile), "auth", "login")
	if session := objectField(result, "session"); code != 0 || session["profile_action"] != "updated" {
		t.Fatalf("a second login into the profile: %d %s, want it updated", code, out)
	}
	listed, err := store.list()
	if err != nil {
		t.Fatal(err)
	}
	for name, profile := range listed["profiles"].(map[string]any) {
		fields := profile.(map[string]any)
		if _, shown := fields["session_id"]; shown || fields["session_id_prefix"] != "sessio" {
			t.Fatalf("profile %s lists %v, want the session's start alone", name, fields)
		}
	}
}

// Releases are ordered as semantic versions: by number, not by text; a pre-release below its release; pre-releases by
// their identifiers, a numeric one by number and below an alphanumeric one, a shorter list below a longer it begins. A
// commit a local build appends (7 to 40 lowercase hex digits after a last hyphen) is build metadata, not a pre-release:
// a build of a release, or of a beta, is that release or that beta whatever its commit; six hex digits are an
// identifier still.
func TestReleasesAreOrderedAsSemanticVersions(t *testing.T) {
	for _, c := range []struct {
		left, right string
		want        int
	}{
		{"1.0.4972", "1.0.4947", 1},
		{"1.0.10", "1.0.9", 1},
		{"0.9.0", "1.0.0", -1},
		{"1.0.4972", "1.0.4972", 0},
		{"1.0.4972-rc.1", "1.0.4972", -1},
		{"0.2.0-ci.7", "0.2.0-ci.8", -1},
		{"0.2.0-ci.10", "0.2.0-ci.9", 1},
		{"0.2.0-1", "0.2.0-alpha", -1},
		{"0.2.0-alpha", "0.2.0-alpha.1", -1},
		{"0.2.0-beta", "0.2.0-alpha.9", 1},
		{"1.0.4952-a338ea1ab", "1.0.4952", 0},
		{"1.0.4961-a338ea1ab", "1.0.4961-f2d833869", 0},
		{"1.0.4952-a338ea1ab", "1.0.4961", -1},
		{"1.0.4972-c8d2611eaa2b483964881d475bd47d4ab73dc9c6", "1.0.4972", 0},
		{"1.0.4972-beta.1-c8d2611ea", "1.0.4972-beta.1", 0},
		{"1.0.4972-beta.1-c8d2611ea", "1.0.4972", -1},
		{"1.0.4972-abcdef", "1.0.4972", -1},
	} {
		if got := compareRelease(c.left, c.right); got != c.want {
			t.Errorf("compareRelease(%s, %s) = %d, want %d", c.left, c.right, got, c.want)
		}
		if got := compareRelease(c.right, c.left); got != -c.want {
			t.Errorf("compareRelease(%s, %s) = %d, want %d", c.right, c.left, got, -c.want)
		}
	}
}

// A channel's answer, as printed and as saved to its result file, shows the start of its session's id alone: the
// session's meta the server sends is what a person pastes on too, as every output a terminal shows is.
func TestAChannelAnswerAndItsResultFileShowTheStartOfTheSessionAlone(t *testing.T) {
	a := newDeployment(t, "session-0123456789abcdef")
	store := Store{t.TempDir()}
	if err := store.save(a.profile, false); err != nil {
		t.Fatal(err)
	}
	code, result, out, _ := run(t, store, a.server.Client(), "", "describe", "x", "--env", a.profile.EnvironmentID)
	meta := objectField(result, "meta")
	if code != 0 || strings.Contains(out, "0123456789abcdef") || objectField(meta, "session")["session_id_prefix"] != "sessio" {
		t.Fatalf("describe: %d %s, want the session's start alone", code, out)
	}
	saved, err := os.ReadFile(stringField(meta, "result_file"))
	if err != nil || strings.Contains(string(saved), "0123456789abcdef") || !strings.Contains(string(saved), `"session_id_prefix":"sessio"`) {
		t.Fatalf("the result file %s: %v, want the session's start alone", saved, err)
	}
}
