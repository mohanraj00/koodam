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
	"net"
	"net/netip"
	"slices"
	"strings"
	"unicode"
)

// ReasonHostNotAllowed is the reason of a call that the Profile host list refuses.
const ReasonHostNotAllowed = "EgressHostNotAllowed"

type hostRule struct {
	name  string
	port  string
	below bool
}

func hostRules(entries []string) []hostRule {
	rules := make([]hostRule, 0, len(entries))
	for _, entry := range entries {
		host, port, err := net.SplitHostPort(entry)
		if err != nil {
			host = strings.Trim(entry, "[]")
		}
		host, below := strings.CutPrefix(normalHost(host), wildcard)
		rules = append(rules, hostRule{name: host, port: port, below: below})
	}
	return rules
}

// AllowsHost checks the lists of the Profiles that have the namespace in their status.
// A Profile with no list makes no check. An empty list refuses each host.
func (q *Quarantines) AllowsHost(namespace, host, port string) bool {
	if namespace == "" {
		return true
	}
	// The HTTP transport converts international names to ASCII before it dials. Require the
	// ASCII form so that lower case conversion cannot match a different name.
	ascii := strings.IndexFunc(host, func(c rune) bool { return c > unicode.MaxASCII }) < 0
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	_, ipErr := netip.ParseAddr(host)
	port = strings.TrimLeft(port, "0")
	q.mu.Lock()
	defer q.mu.Unlock()
	for profile, rules := range q.allowHosts {
		if !slices.Contains(q.bound[profile], namespace) {
			continue
		}
		if !ascii || !slices.ContainsFunc(rules, func(rule hostRule) bool {
			if rule.port != "" && rule.port != port {
				return false
			}
			if rule.below {
				return ipErr != nil && strings.HasSuffix(host, "."+rule.name)
			}
			return host == rule.name
		}) {
			return false
		}
	}
	return true
}

// hostRefusal checks the host before the proxy sends a DNS query or uses an open connection.
func (p *Proxy) hostRefusal(namespace, host, port string) string {
	if p.outOfZone(host) {
		return ReasonOutOfZone
	}
	if p.AllowsHost != nil && !p.AllowsHost(namespace, host, port) {
		return ReasonHostNotAllowed
	}
	return ""
}
