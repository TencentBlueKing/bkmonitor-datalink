// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cli

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// The deployment serves the alarmd-cli built from its own commit, and says
// which version that is at api/cli/version. A CLI of another version still
// works -- the channel is versioned on its own -- but its help, its
// commands and the operations it knows can differ from what the deployment
// documents, so the person is told once at login and at each discover. A CLI
// older than the deployment is given the command that installs the one it
// serves; one newer is told it is newer and goes on: one CLI on a machine
// serves every deployment it logs in to, and installing an older one's would
// take it below the newest of them. There is no self update.

// releaseVersion is a version a release build is stamped with, the form the
// Makefile accepts for VERSION (pre-releases included); a local or
// development build is not compared.
var releaseVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)

// commitSuffix is the commit a local build appends to the version it is
// built as (1.0.4952-a338ea1ab): build metadata, not a pre-release, so it is
// set aside before two versions are compared. Six hex digits or fewer are an
// identifier of a pre-release still.
var commitSuffix = regexp.MustCompile(`-[0-9a-f]{7,40}$`)

// versionCheckTimeout bounds the read: the check never holds a command up
// for longer than this.
const versionCheckTimeout = 3 * time.Second

// versionCheck tells on stderr when this CLI is a release of a version other
// than the one the deployment serves: older, with the command that installs
// the served one; newer, that it may be used as it is. A deployment that does
// not serve a version -- an older one (404), one built without the CLI bundled
// (503) -- or that cannot be reached is not a mismatch, and says nothing.
func (a *App) versionCheck(p Profile) {
	if !releaseVersion.MatchString(a.Version) {
		return
	}
	served, ok := a.servedVersion(p)
	if !ok {
		return
	}
	switch order := compareRelease(a.Version, served); {
	case order == 0:
		return
	case order > 0:
		fmt.Fprintf(a.Err, "Note: this alarmd-cli is %s, newer than the %s the deployment serves; it can be used as it is.\n", a.Version, served)
		return
	}
	base := strings.TrimSuffix(p.PublicBaseURL, "/")
	fmt.Fprintf(a.Err, "Warning: this alarmd-cli is %s and the deployment serves %s. Install the matching one: curl -fsSL %s/api/cli/install.sh | sh -s -- --server %s\n",
		a.Version, served, base, base)
}

// compareRelease orders two releaseVersion versions as semantic versions do:
// major, minor and patch by number; a pre-release below its release; two
// pre-releases by their dot-separated identifiers, a numeric one by number
// and below an alphanumeric one, which is ordered by its bytes, a shorter list
// below a longer one it begins. A commit appended to either (commitSuffix)
// is set aside first: a local build of a release is that release. -1, 0 or 1.
func compareRelease(left, right string) int {
	left, right = commitSuffix.ReplaceAllString(left, ""), commitSuffix.ReplaceAllString(right, "")
	l, r := releaseVersion.FindStringSubmatch(left), releaseVersion.FindStringSubmatch(right)
	for index := 1; index <= 3; index++ {
		if order := compareNumeric(l[index], r[index]); order != 0 {
			return order
		}
	}
	switch lp, rp := strings.TrimPrefix(l[4], "-"), strings.TrimPrefix(r[4], "-"); {
	case lp == rp:
		return 0
	case lp == "":
		return 1
	case rp == "":
		return -1
	default:
		return comparePreRelease(strings.Split(lp, "."), strings.Split(rp, "."))
	}
}

// comparePreRelease orders two pre-releases' identifiers (compareRelease).
func comparePreRelease(left, right []string) int {
	for index := 0; index < len(left) && index < len(right); index++ {
		ln, rn := numericIdentifier(left[index]), numericIdentifier(right[index])
		var order int
		switch {
		case ln && rn:
			order = compareNumeric(left[index], right[index])
		case ln:
			order = -1
		case rn:
			order = 1
		default:
			order = strings.Compare(left[index], right[index])
		}
		if order != 0 {
			return order
		}
	}
	switch {
	case len(left) < len(right):
		return -1
	case len(left) > len(right):
		return 1
	}
	return 0
}

// numericIdentifier is whether a pre-release identifier is digits alone.
func numericIdentifier(identifier string) bool {
	if identifier == "" {
		return false
	}
	for _, character := range identifier {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

// compareNumeric orders two digit strings by number, however long, leading
// zeros taken off.
func compareNumeric(left, right string) int {
	left, right = strings.TrimLeft(left, "0"), strings.TrimLeft(right, "0")
	if len(left) != len(right) {
		if len(left) < len(right) {
			return -1
		}
		return 1
	}
	return strings.Compare(left, right)
}

// servedVersion is the version the deployment says it serves, when it says
// one.
func (a *App) servedVersion(p Profile) (string, bool) {
	client, u, release, err := a.environmentClient(p)
	defer release()
	if err != nil {
		return "", false
	}
	client.Timeout = versionCheckTimeout
	u.Path += "api/cli/version"
	request, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return "", false
	}
	request.Header.Set("User-Agent", "alarmd-cli/"+a.Version)
	response, err := client.Do(request)
	if err != nil {
		return "", false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 65))
	if err != nil || len(data) > 64 {
		return "", false
	}
	served := strings.TrimSpace(string(data))
	if !releaseVersion.MatchString(served) {
		return "", false
	}
	return served, true
}
