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

package runtime

import (
	"cuelang.org/go/cue/ast"
	"cuelang.org/go/cue/literal"
)

// The effects a function may declare. A function that declares none writes.
const (
	// EffectNone is pure computation: the function touches nothing outside the render.
	EffectNone  = "none"
	EffectRead  = "read"
	EffectList  = "list"
	EffectWrite = "write"
)

// Function is what a package says about one of its functions: the definition that declares it, what it does
// to the world (#effect) and what it belongs with (#groups).
type Function struct {
	Name   string
	Effect string
	Groups []string
}

// FunctionsOf reads a package's functions, by their #do, from the top-level definitions of its files. An
// #effect other than none, read, list or write, or one that is not a string literal, is write, so a read grant never
// covers a function that does not plainly say it reads or is pure; a #groups that is not a list of string literals is none.
func FunctionsOf(p CUETemplater) map[string]Function {
	out := map[string]Function{}
	for _, bi := range p.GetImports() {
		for _, f := range bi.Files {
			for _, d := range f.Decls {
				field, ok := d.(*ast.Field)
				if !ok {
					continue
				}
				st, ok := field.Value.(*ast.StructLit)
				if !ok {
					continue
				}
				name, _, _ := ast.LabelName(field.Label)
				fn := Function{Name: name, Effect: EffectWrite}
				var do string
				for _, el := range st.Elts {
					inner, ok := el.(*ast.Field)
					if !ok {
						continue
					}
					switch label, _, _ := ast.LabelName(inner.Label); label {
					case "#do":
						do = stringLit(inner.Value)
					case "#effect":
						if e := stringLit(inner.Value); e == EffectNone || e == EffectRead || e == EffectList {
							fn.Effect = e
						}
					case "#groups":
						if list, ok := inner.Value.(*ast.ListLit); ok {
							for _, x := range list.Elts {
								if g := stringLit(x); g != "" {
									fn.Groups = append(fn.Groups, g)
								}
							}
						}
					}
				}
				if do != "" {
					out[do] = fn
				}
			}
		}
	}
	return out
}

func stringLit(e ast.Expr) string {
	lit, ok := e.(*ast.BasicLit)
	if !ok {
		return ""
	}
	s, err := literal.Unquote(lit.Value)
	if err != nil {
		return ""
	}
	return s
}
