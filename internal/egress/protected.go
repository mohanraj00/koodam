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

package egress

import (
	"time"

	"github.com/mohanraj00/koodam/internal/protect"
)

// ProtectedSpanVersion is the version of the protected record in docs/protected-records.md. A
// reader of version 2 skips it, because it has no source.
const ProtectedSpanVersion = 3

// ProtectedSpan is the record of one call of a protected App. Each field has a fixed set of
// values, a number, or a name that the operator or the proxy gives. It has no text from the pod:
// no host, no SNI, no port, no address and no pod, user or run label.
type ProtectedSpan struct {
	V          int       `json:"v"`
	Profile    string    `json:"profile"`
	Time       time.Time `json:"time"`
	DurationMS float64   `json:"durationMs"`
	Kind       string    `json:"kind"`
	Method     string    `json:"method,omitempty"`
	Path       string    `json:"path,omitempty"`
	Status     int       `json:"status,omitempty"`
	BytesIn    int64     `json:"bytesIn"`
	BytesOut   int64     `json:"bytesOut"`
	Result     string    `json:"result"`
	Reason     string    `json:"reason,omitempty"`
	Namespace  string    `json:"namespace,omitempty"`
	App        string    `json:"app,omitempty"`
	AppVersion string    `json:"appVersion,omitempty"`
	Zone       string    `json:"zone,omitempty"`
}

// protects is true if the record of the call must be the protected one. A call with no identity and
// no namespace can come from a protected App, so it is protected too if the operator protects an App.
func protects(apps protect.Apps, sp *Span) bool {
	switch {
	case sp.App != "":
		return apps.Has(sp.Namespace, sp.App)
	case sp.Agent != "" || sp.Workspace != "":
		return false
	case sp.Namespace != "":
		// The control span of an AppVersion and the span of a connection limit do not name the App.
		return apps.InNamespace(sp.Namespace)
	}
	return apps.Any()
}

// protectedSpan makes the protected record from the permitted fields.
func protectedSpan(sp *Span) ProtectedSpan {
	out := ProtectedSpan{V: ProtectedSpanVersion, Profile: protect.Profile, Time: sp.Time, DurationMS: sp.DurationMS,
		Kind: sp.Kind, Method: sp.Method, Path: sp.Path, Status: sp.Status, BytesIn: sp.BytesIn, BytesOut: sp.BytesOut,
		Result: sp.Result, Zone: sp.Zone, Namespace: sp.Namespace, App: sp.App, AppVersion: sp.AppVersion}
	// The reason of a control span is text of the person who made the Hold.
	if sp.Kind != KindControl {
		out.Reason = sp.Reason
	}
	return out
}
