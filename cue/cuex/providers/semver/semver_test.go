/*
Copyright 2026 The KubeVela Authors.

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

package semver_test

import (
	"context"
	"testing"

	"cuelang.org/go/cue"
	"github.com/stretchr/testify/require"

	"github.com/kubevela/pkg/cue/cuex"
	"github.com/kubevela/pkg/cue/cuex/providers/semver"
)

func TestHighestOf(t *testing.T) {
	tags := []string{"latest", "v1.2.0", "1.10.0", "1.9.3", "2.0.0-rc.1", "2.0.0", "sha-abc"}
	cases := map[string]struct{ rng, want, err string }{
		"any":                 {"", "2.0.0", ""},
		"a caret range":       {"^1", "1.10.0", ""},
		"kept as written":     {"~1.2", "v1.2.0", ""},
		"a prerelease is out": {">=2.0.0-0 <2.0.0", "2.0.0-rc.1", ""},
		"nothing within":      {"^3", "", "no version within ^3"},
		"not a range":         {"one", "", `range "one"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := semver.HighestOf(tags, c.rng)
			if c.err != "" {
				require.ErrorContains(t, err, c.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
	_, err := semver.HighestOf([]string{"latest"}, "")
	require.ErrorContains(t, err, "no semver versions")

	got, err := semver.HighestOf([]string{"1.10.0", "2.0.0-rc.1"}, "")
	require.NoError(t, err)
	require.Equal(t, "1.10.0", got, "no range takes releases only, as a range does")
	_, err = semver.HighestOf([]string{"2.0.0-rc.1"}, "")
	require.ErrorContains(t, err, "no released versions")
}

// A template calls both through the compiler, as a definition would.
func TestTheCalls(t *testing.T) {
	compiler := cuex.NewCompilerWithInternalPackages(semver.Package)
	v, err := compiler.CompileString(context.Background(), `
import "vela/semver"

pick: semver.#Highest & {$params: {versions: ["1.0.0", "1.4.2", "2.1.0"], range: "<2"}}
fits: semver.#Satisfies & {$params: {version: pick.$returns.version, range: "^1.4"}}
nope: semver.#Satisfies & {$params: {version: "latest", range: "*"}}
`)
	require.NoError(t, err)
	got, err := v.LookupPath(cue.ParsePath("pick.$returns.version")).String()
	require.NoError(t, err)
	require.Equal(t, "1.4.2", got)
	ok, err := v.LookupPath(cue.ParsePath("fits.$returns.ok")).Bool()
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = v.LookupPath(cue.ParsePath("nope.$returns.ok")).Bool()
	require.NoError(t, err)
	require.False(t, ok, "a tag that is not semver is within no range")
}
