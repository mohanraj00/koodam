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

package utils

import (
	"strings"
	"testing"
)

type obj struct {
	name   string
	labels map[string]string
}

func (o obj) GetLabels() map[string]string { return o.labels }

func names(objs []obj) []string {
	n := make([]string, 0, len(objs))
	for _, o := range objs {
		n = append(n, o.name)
	}
	return n
}

func TestOwnedByKeepsOnlyTheObjectsOfTheRun(t *testing.T) {
	objs := []obj{
		{"this-run", map[string]string{RunLabel: "run-a", "other": "x"}},
		{"other-run", map[string]string{RunLabel: "run-b"}},
		{"no-run-label", map[string]string{"other": "run-a"}},
		{"no-labels", nil},
		{"empty-run-label", map[string]string{RunLabel: ""}},
	}
	got := names(OwnedBy(objs, "run-a"))
	if len(got) != 1 || got[0] != "this-run" {
		t.Fatalf("OwnedBy(run-a) = %v, want [this-run]", got)
	}
	if got := OwnedBy(objs, ""); got != nil {
		t.Fatalf("OwnedBy with an empty run ID = %v, want no object", names(got))
	}
}

func TestNewRunIDIsDifferentEachTime(t *testing.T) {
	a, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	if a == "" || a == b || !strings.HasPrefix(a, "run-") {
		t.Fatalf("NewRunID gave %q and %q", a, b)
	}
}

func TestCheckNoAgents(t *testing.T) {
	if err := CheckNoAgents("ns", nil); err != nil {
		t.Fatalf("CheckNoAgents with no Agents = %v, want nil", err)
	}
	err := CheckNoAgents("koodam-e2e", []string{"normal", "budget"})
	if err == nil {
		t.Fatal("CheckNoAgents with 2 Agents gave no error")
	}
	for _, want := range []string{"koodam-e2e", "2 Agents", "budget, normal", "does not delete them"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error %q does not contain %q", err, want)
		}
	}
}
