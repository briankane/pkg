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

// Package semver is the vela/semver CueX package: choosing and checking
// versions by semver range.
package semver

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/Masterminds/semver/v3"

	"github.com/kubevela/pkg/cue/cuex/providers"
	cuexruntime "github.com/kubevela/pkg/cue/cuex/runtime"
	"github.com/kubevela/pkg/util/runtime"
)

// HighestVars are #Highest's parameters.
type HighestVars struct {
	Versions []string `json:"versions"`
	Range    string   `json:"range,omitempty"`
}

// HighestResult is the version #Highest chose.
type HighestResult struct {
	Version string `json:"version"`
}

// HighestParams .
type HighestParams providers.Params[HighestVars]

// HighestReturns .
type HighestReturns providers.Returns[HighestResult]

// Highest returns the highest of the versions within the range.
func Highest(_ context.Context, p *HighestParams) (*HighestReturns, error) {
	v, err := HighestOf(p.Params.Versions, p.Params.Range)
	if err != nil {
		return nil, err
	}
	return &HighestReturns{Returns: HighestResult{Version: v}}, nil
}

// HighestOf returns the highest of names within constraint, as written in
// names. Names that are not semver are skipped; an empty constraint takes any
// release, and a prerelease only as a range admits one.
func HighestOf(names []string, constraint string) (string, error) {
	var c *semver.Constraints
	if constraint != "" {
		var err error
		if c, err = semver.NewConstraint(constraint); err != nil {
			return "", fmt.Errorf("range %q: %w", constraint, err)
		}
	}
	best, bestName, prereleases := (*semver.Version)(nil), "", false
	for _, n := range names {
		v, err := semver.NewVersion(n)
		if err != nil || (c != nil && !c.Check(v)) {
			continue
		}
		if c == nil && v.Prerelease() != "" {
			prereleases = true
			continue
		}
		if best == nil || v.GreaterThan(best) {
			best, bestName = v, n
		}
	}
	if best == nil {
		if constraint == "" && prereleases {
			return "", fmt.Errorf("no released versions; a range such as >=1.0.0-0 admits prereleases")
		}
		if constraint == "" {
			return "", fmt.Errorf("no semver versions")
		}
		return "", fmt.Errorf("no version within %s", constraint)
	}
	return bestName, nil
}

// SatisfiesVars are #Satisfies's parameters.
type SatisfiesVars struct {
	Version string `json:"version"`
	Range   string `json:"range"`
}

// SatisfiesResult says whether the version is within the range.
type SatisfiesResult struct {
	OK bool `json:"ok"`
}

// SatisfiesParams .
type SatisfiesParams providers.Params[SatisfiesVars]

// SatisfiesReturns .
type SatisfiesReturns providers.Returns[SatisfiesResult]

// Satisfies says whether a version is within a range. A version that is not
// semver is not within any.
func Satisfies(_ context.Context, p *SatisfiesParams) (*SatisfiesReturns, error) {
	c, err := semver.NewConstraint(p.Params.Range)
	if err != nil {
		return nil, fmt.Errorf("range %q: %w", p.Params.Range, err)
	}
	v, err := semver.NewVersion(p.Params.Version)
	return &SatisfiesReturns{Returns: SatisfiesResult{OK: err == nil && c.Check(v)}}, nil
}

// ProviderName .
const ProviderName = "semver"

//go:embed semver.cue
var template string

// Package .
var Package = runtime.Must(cuexruntime.NewInternalPackage(ProviderName, template, map[string]cuexruntime.ProviderFn{
	"highest":   cuexruntime.GenericProviderFn[HighestParams, HighestReturns](Highest),
	"satisfies": cuexruntime.GenericProviderFn[SatisfiesParams, SatisfiesReturns](Satisfies),
}))
