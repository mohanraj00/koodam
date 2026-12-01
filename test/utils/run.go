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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

// RunLabel is on each Agent that the e2e suite makes. Its value is the run ID of the suite run
// that made the Agent. The external mode deletes only the Agents with the run ID of the run.
const RunLabel = "e2e.koodam.dev/run"

// Labeled is an object with labels, for example a Kubernetes object.
type Labeled interface {
	GetLabels() map[string]string
}

// NewRunID returns a random run ID for RunLabel. Two runs do not get the same ID.
func NewRunID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "run-" + hex.EncodeToString(b), nil
}

// OwnedBy returns the objects that have RunLabel with the value runID. If runID is empty, it
// returns no object. Thus an object with no run ID is never in the result.
func OwnedBy[T Labeled](objs []T, runID string) []T {
	if runID == "" {
		return nil
	}
	var owned []T
	for _, o := range objs {
		if o.GetLabels()[RunLabel] == runID {
			owned = append(owned, o)
		}
	}
	return owned
}

// CheckNoAgents returns an error if names is not empty. names has the Agents in the namespace ns
// before the suite makes an Agent. The suite did not make these Agents in this run, so it does not
// delete them, and a spec can fail on a name that exists.
func CheckNoAgents(ns string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	names = slices.Sorted(slices.Values(names))
	return fmt.Errorf("the namespace %s has %d Agents that this run did not make: %s. "+
		"The suite does not delete them. Delete them, or use a different cluster, "+
		"and then run the suite again", ns, len(names), strings.Join(names, ", "))
}
