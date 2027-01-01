/*
Copyright 2026 Mohan Raj.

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

// Package protect names the Apps whose operational records have no identifying field
// (docs/protected-records.md). The operator selects the Apps. A request, a claim and a pod
// header have no effect on the selection.
package protect

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// Profile is the value of the field "profile" in each protected record.
const Profile = "protected"

// Apps is the set of the protected Apps. The zero value has no App, and == compares 2 sets.
type Apps struct {
	// list has each namespace/name with a comma before it and after it.
	list string
}

// Parse reads a comma-separated list of namespace/name. An empty list has no App.
func Parse(list string) (Apps, error) {
	if list == "" {
		return Apps{}, nil
	}
	for item := range strings.SplitSeq(list, ",") {
		namespace, name, ok := strings.Cut(item, "/")
		if !ok || len(validation.IsDNS1123Label(namespace)) > 0 || !ValidAppName(name) {
			return Apps{}, fmt.Errorf("the protected App %q is not namespace/name", item)
		}
	}
	return Apps{list: "," + list + ","}, nil
}

// ValidAppName is true for each name that an App with an AppVersion can have. It can have dots. The
// controller writes it in a label, so it has the length limit of a label value.
func ValidAppName(name string) bool {
	return len(validation.IsDNS1123Subdomain(name)) == 0 && len(validation.IsValidLabelValue(name)) == 0
}

// Any is true if the operator protects one App or more.
func (a Apps) Any() bool { return a.list != "" }

// Has is true if the operator protects the App.
func (a Apps) Has(namespace, name string) bool {
	return strings.Contains(a.list, ","+namespace+"/"+name+",")
}

// InNamespace is true if the namespace has a protected App. A record of a tenant names no App, so
// it uses this rule.
func (a Apps) InNamespace(namespace string) bool {
	return strings.Contains(a.list, ","+namespace+"/")
}
