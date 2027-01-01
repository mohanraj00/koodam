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

package protect

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	a, err := Parse("dev/shop,stage/books")
	if err != nil || !a.Any() || !a.Has("dev", "shop") || !a.Has("stage", "books") {
		t.Fatalf("the list is not correct: %v, %v", a, err)
	}
	// An App of a different namespace, or a part of a name, is not protected.
	if a.Has("stage", "shop") || a.Has("dev", "sho") || a.InNamespace("de") || !a.InNamespace("dev") {
		t.Errorf("the set has a wrong App: %v", a)
	}
	if a, err := Parse(""); err != nil || a.Any() || a.Has("", "") || a.InNamespace("") {
		t.Errorf("an empty list: %v, %v", a, err)
	}
	// An App name can have dots and 63 characters.
	long := strings.Repeat("a", 63)
	if a, err := Parse("dev/shop.api,dev/" + long); err != nil || !a.Has("dev", "shop.api") || !a.Has("dev", long) ||
		a.Has("dev", "shop") || a.Has("dev", "api") {
		t.Errorf("a name with dots or 63 characters: %v, %v", a, err)
	}
	for _, bad := range []string{"shop", "dev/", "/shop", "dev/shop,", "dev/shop/v1", "dev/Shop", "dev/shop..api", "dev/.shop", "dev.a/shop",
		"dev/" + long + "a", "dev/shop, a/b", "*/*"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q has no error", bad)
		}
	}
}
