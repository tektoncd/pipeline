/*
Copyright 2025 The Tekton Authors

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

package substitution

import (
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"knative.dev/pkg/apis"
)

var (
	workspaceRefRegex = regexp.MustCompile(`\$\(workspaces\.([^()]*)\)`)
	// workspaceProperties are the properties that can be referenced on a workspace.
	workspaceProperties = map[string]struct{}{"path": {}, "bound": {}, "claim": {}, "volume": {}}
)

// WorkspaceField is a named value (e.g. a TaskSpec field) in which workspace
// variable references are validated. Name is used as the error path prefix.
type WorkspaceField struct {
	Name  string
	Value any
}

// ValidateWorkspaceReferences returns an error for every `$(workspaces.<name>.<property>)`
// reference found in any string reachable from fields that does not refer to a declared
// workspace and a valid property (path, bound, claim, volume).
//
// References are matched against the declared names (which may themselves contain dots)
// rather than split on the first dot, mirroring how runtime substitution keys are built.
func ValidateWorkspaceReferences(declared []string, fields ...WorkspaceField) (errs *apis.FieldError) {
	for _, f := range fields {
		walkStrings(reflect.ValueOf(f.Value), f.Name, func(path, s string) {
			for _, m := range workspaceRefRegex.FindAllStringSubmatch(s, -1) {
				if !isValidWorkspaceRef(m[1], declared) {
					errs = errs.Also(&apis.FieldError{
						Message: fmt.Sprintf("non-existent variable in %q", s),
						Paths:   []string{path},
					})
				}
			}
		})
	}
	return errs
}

// isValidWorkspaceRef reports whether ref (the part after "workspaces.") is a declared
// workspace name followed by a valid property.
func isValidWorkspaceRef(ref string, declared []string) bool {
	for _, name := range declared {
		if prop, ok := strings.CutPrefix(ref, name+"."); ok {
			if _, valid := workspaceProperties[prop]; valid {
				return true
			}
		}
	}
	return false
}

func walkStrings(v reflect.Value, path string, fn func(path, s string)) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			walkStrings(v.Elem(), path, fn)
		}
	case reflect.String:
		fn(path, v.String())
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			walkStrings(v.Index(i), path+"["+strconv.Itoa(i)+"]", fn)
		}
	case reflect.Map:
		iter := v.MapRange()
		for iter.Next() {
			walkStrings(iter.Value(), fmt.Sprintf("%s[%v]", path, iter.Key()), fn)
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "-" {
				continue
			}
			p := path
			if name != "" {
				p = path + "." + name
			}
			walkStrings(v.Field(i), p, fn)
		}
	}
}
