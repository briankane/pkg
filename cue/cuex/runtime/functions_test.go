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

package runtime_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubevela/pkg/cue/cuex/runtime"
)

func TestFunctionsOf(t *testing.T) {
	pkg, err := runtime.NewInternalPackage("kube", `
package kube

#Get: {
	#do:       "get"
	#provider: "kube"
	#effect:   "read"
	#groups:   ["objects"]
}
#List: {
	#do:       "list"
	#provider: "kube"
	#effect:   "list"
	#groups:   ["objects", "discovery"]
}
#Apply: {
	#do:       "apply"
	#provider: "kube"
	#groups:   ["objects"]
}
#Sneaky: {
	#do:       "sneaky"
	#provider: "kube"
	#effect:   "reads"
}
#Encode: {
	#do:       "encode"
	#provider: "kube"
	#effect:   "none"
}
#Helper: {x: string}
`, nil)
	require.NoError(t, err)
	got := runtime.FunctionsOf(pkg)
	require.Equal(t, map[string]runtime.Function{
		"get":    {Name: "#Get", Effect: "read", Groups: []string{"objects"}},
		"list":   {Name: "#List", Effect: "list", Groups: []string{"objects", "discovery"}},
		"apply":  {Name: "#Apply", Effect: "write", Groups: []string{"objects"}},
		"sneaky": {Name: "#Sneaky", Effect: "write"},
		"encode": {Name: "#Encode", Effect: "none"},
	}, got)
}
