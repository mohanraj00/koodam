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
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The kinds of a marker. A record can never hold a body. The page docs/records.md names the
// records that can hold each other kind, with one column for each kind.
const (
	MarkerRequest   = "request body"
	MarkerResponse  = "response body"
	MarkerCaller    = "caller"
	MarkerTenant    = "tenant"
	MarkerNamespace = "namespace"
)

const columnBody = "body"

// recordColumns are the columns of the tables in docs/records.md after the name of the record.
var recordColumns = []string{"location", columnBody, MarkerCaller, MarkerTenant, MarkerNamespace}

// RecordList gives the permitted marker kinds of each record in docs/records.md.
type RecordList map[string][]string

// Record is the full text of one record at the end of the test path.
type Record struct {
	Name, Text string
	// Empty tells why the record has no text, for example "no store". If it is not set, a
	// record with no text is an error, because a search of nothing finds nothing.
	Empty string
	// Need has the marker kinds that the record must have. They show that the search reads the
	// correct record.
	Need []string
}

// ReadRecordList reads the tables of docs/records.md. Each table with "Record" as its first column
// must have all the columns, and each value must be "yes" or "no".
func ReadRecordList(page string) (RecordList, error) {
	list := RecordList{}
	inTable := false
	for line := range strings.Lines(page) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			inTable = false
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if strings.EqualFold(cells[0], "record") {
			if !slices.EqualFunc(cells[1:], recordColumns, strings.EqualFold) {
				return nil, fmt.Errorf("the table of the records has the columns %q", cells)
			}
			inTable = true
			continue
		}
		if !inTable || strings.HasPrefix(cells[0], "---") {
			continue
		}
		name := cells[0]
		if len(cells) != len(recordColumns)+1 || name == "" {
			return nil, fmt.Errorf("the row of the record %q is not complete", name)
		}
		if _, ok := list[name]; ok {
			return nil, fmt.Errorf("the record %q is in the page 2 times", name)
		}
		permitted := []string{}
		for i, column := range recordColumns[1:] {
			switch value := cells[i+2]; {
			case value == "no":
			case value == "yes" && column != columnBody:
				permitted = append(permitted, column)
			default:
				return nil, fmt.Errorf("the record %q has the value %q for %s", name, value, column)
			}
		}
		list[name] = permitted
	}
	if len(list) == 0 {
		return nil, errors.New("the page has no table of the records")
	}
	return list, nil
}

// SearchRecords looks for each marker in each record. markers has the value of each marker kind.
// The report has one line for each record, with no marker value. The error has each record that
// has a body, that has a marker which the list does not permit, that is empty with no reason, or
// that does not have a necessary marker. It also has each record of the list with no search.
func SearchRecords(list RecordList, records []Record, markers map[string]string) (report []string, err error) {
	var faults []error
	fault := func(format string, args ...any) { faults = append(faults, fmt.Errorf(format, args...)) }
	kinds := slices.Sorted(maps.Keys(markers))
	for _, kind := range []string{MarkerRequest, MarkerResponse, MarkerCaller, MarkerTenant, MarkerNamespace} {
		if markers[kind] == "" {
			fault("the search has no marker for the %s", kind)
		}
	}
	if len(faults) > 0 {
		return nil, errors.Join(faults...)
	}
	searched := map[string]bool{}
	for _, r := range records {
		if searched[r.Name] {
			fault("the record %q is in the search 2 times", r.Name)
		}
		searched[r.Name] = true
		if strings.TrimSpace(r.Text) == "" {
			if r.Empty == "" || len(r.Need) > 0 {
				fault("the record %q has no text", r.Name)
			}
			report = append(report, fmt.Sprintf("%s: %s", r.Name, cmp.Or(r.Empty, "no text")))
			continue
		}
		text, found := strings.ToLower(r.Text), []string{}
		for _, kind := range kinds {
			if strings.Contains(text, strings.ToLower(markers[kind])) {
				found = append(found, kind)
				if !slices.Contains(list[r.Name], kind) {
					fault("the record %q has the marker of the %s", r.Name, kind)
				}
			}
		}
		for _, kind := range r.Need {
			if !slices.Contains(found, kind) {
				fault("the record %q does not have the marker of the %s", r.Name, kind)
			}
		}
		report = append(report, fmt.Sprintf("%s: found [%s]", r.Name, strings.Join(found, ", ")))
	}
	for _, name := range slices.Sorted(maps.Keys(list)) {
		if !searched[name] {
			fault("the test does not search the record %q", name)
		}
	}
	return report, errors.Join(faults...)
}
