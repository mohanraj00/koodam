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
	"os"
	"strings"
	"testing"
)

const recordPage = `
| Kind | Value |
|---|---|
| other | table |

| Record | Location | Body | Caller | Tenant | Namespace |
|---|---|---|---|---|---|
| span | the check pod | no | yes | yes | no |
| cache | memory | no | no | no | no |
`

var recordMarkers = map[string]string{MarkerRequest: "marker-body-3f9c", MarkerResponse: "marker-reply-81d0",
	MarkerCaller: "marker-caller-55aa", MarkerTenant: "marker-tenant-1b2c", MarkerNamespace: "marker-ns-c2e7"}

// goodRecords are records that follow recordPage.
func goodRecords() []Record {
	return []Record{
		{Name: "span", Text: "caller=marker-caller-55aa tenant=marker-tenant-1b2c", Need: []string{MarkerCaller}},
		{Name: "cache", Empty: "no store"},
	}
}

func TestSearchRecords(t *testing.T) {
	list, err := ReadRecordList(recordPage)
	if err != nil {
		t.Fatal(err)
	}
	report, err := SearchRecords(list, goodRecords(), recordMarkers)
	if err != nil {
		t.Errorf("the good records give an error: %v", err)
	}
	if got := strings.Join(report, "; "); got != "span: found [caller, tenant]; cache: no store" {
		t.Errorf("the report is %q", got)
	}

	for name, c := range map[string]struct {
		change func([]Record) []Record
		want   string
	}{
		"a planted line with the request body": {func(r []Record) []Record {
			r[0].Text += "\nerror: input marker-body-3f9c"
			return r
		}, `"span" has the marker of the request body`},
		"a planted line with the response body": {func(r []Record) []Record {
			r[0].Text += "\nMARKER-REPLY-81D0"
			return r
		}, `"span" has the marker of the response body`},
		"a label that the page does not list": {func(r []Record) []Record {
			r[0].Text += " ns=marker-ns-c2e7"
			return r
		}, `"span" has the marker of the namespace`},
		"a label in a record that is not in the page": {func(r []Record) []Record {
			return append(r, Record{Name: "table", Text: "marker-tenant-1b2c"})
		}, `"table" has the marker of the tenant`},
		"an empty record with no reason": {func(r []Record) []Record {
			r[1].Empty = ""
			return r
		}, `"cache" has no text`},
		"an empty necessary record": {func(r []Record) []Record {
			r[0].Text, r[0].Empty = "", "no store"
			return r
		}, `"span" has no text`},
		"a record with no necessary marker": {func(r []Record) []Record {
			r[0].Text = "no label"
			return r
		}, `"span" does not have the marker of the caller`},
		"a record of the page with no search": {func(r []Record) []Record { return r[:1] },
			`does not search the record "cache"`},
	} {
		report, err := SearchRecords(list, c.change(goodRecords()), recordMarkers)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: the error is %v", name, err)
			continue
		}
		for kind, value := range recordMarkers {
			if strings.Contains(err.Error()+strings.Join(report, "\n"), value) {
				t.Errorf("%s: the output has the marker of the %s", name, kind)
			}
		}
	}

	if _, err := SearchRecords(list, goodRecords(), map[string]string{MarkerCaller: "x"}); err == nil {
		t.Error("a search with no body marker passes")
	}
}

func TestReadRecordListRefuses(t *testing.T) {
	for name, page := range map[string]string{
		"no table":           "text",
		"a body":             strings.Replace(recordPage, "pod | no", "pod | yes", 1),
		"an unclear value":   strings.Replace(recordPage, "memory | no", "memory | perhaps", 1),
		"a missing column":   strings.Replace(recordPage, "Caller | ", "", 1),
		"a short row":        strings.Replace(recordPage, "memory | ", "", 1),
		"the same row again": recordPage + "| span | x | no | no | no | no |\n",
	} {
		if _, err := ReadRecordList(page); err == nil {
			t.Errorf("%s: the page is accepted", name)
		}
	}
}

func TestRecordsPage(t *testing.T) {
	page, err := os.ReadFile("../../docs/records.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRecordList(string(page)); err != nil {
		t.Error(err)
	}
}
