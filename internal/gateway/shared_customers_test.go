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

package gateway

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func sharedFake(t *testing.T, tenants int) (*customerFake, *SharedCustomers) {
	t.Helper()
	f := newCustomerFake()
	s := &SharedCustomers{LiteLLM: customerClient(f), MaxAge: time.Hour}
	for i := range tenants {
		if err := s.SetCustomer(t.Context(), CustomerSpec{ID: fmt.Sprintf("dev/t-%d", i), Budget: 5, Period: time.Hour}); err != nil {
			t.Fatal(err)
		}
		f.customers[fmt.Sprintf("dev/t-%d", i)][fieldSpend] = float64(i)
	}
	f.calls = nil
	return f, s
}

// Many tenants at the same time share one read, and each one gets its own spend.
func TestSharedCustomersReadOneTime(t *testing.T) {
	f, s := sharedFake(t, 20)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			got, err := s.CustomerUsage(t.Context(), fmt.Sprintf("dev/t-%d", i))
			if err != nil || got.Spend != float64(i) {
				t.Errorf("tenant %d: got %+v, %v", i, got, err)
			}
		})
	}
	wg.Wait()
	if f.count("/customer/list") != 1 || f.count("/customer/info") != 0 || f.count("/spend/logs/v2") != 20 {
		t.Errorf("the gateway got %v", f.calls)
	}
}

// A write after the list makes the next read of that customer alone. An old list would give the
// old period, or a customer that is deleted.
func TestSharedCustomersAfterAWrite(t *testing.T) {
	f, s := sharedFake(t, 2)
	if _, err := s.CustomerUsage(t.Context(), "dev/t-0"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCustomer(t.Context(), CustomerSpec{ID: "dev/t-0", Budget: 9, Period: 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	before := f.count("/customer/info")
	if _, err := s.CustomerUsage(t.Context(), "dev/t-0"); err != nil || f.count("/customer/info") != before+1 {
		t.Errorf("the read after the write used the old list: %v", err)
	}
	if err := s.DeleteCustomer(t.Context(), "dev/t-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CustomerUsage(t.Context(), "dev/t-1"); !errors.Is(err, ErrCustomerNotFound) {
		t.Errorf("a deleted customer gives %v", err)
	}
	s.read = time.Time{}
	before = f.count("/customer/info")
	if _, err := s.CustomerUsage(t.Context(), "dev/t-0"); err != nil || f.count("/customer/info") != before {
		t.Errorf("the next list does not have the written customer: %v", err)
	}
	if len(s.changed) != 0 {
		t.Errorf("the next list keeps %d old writes", len(s.changed))
	}
}

// If the list fails, each customer is read alone, and the list is not asked at each read. A
// customer with a different budget is read alone too, and gives the error of LiteLLM.
func TestSharedCustomersFallback(t *testing.T) {
	f, s := sharedFake(t, 2)
	f.customers["dev/t-1"][fieldBudgetID] = otherBudget
	if _, err := s.CustomerUsage(t.Context(), "dev/t-1"); !errors.Is(err, ErrCustomerNotFound) {
		t.Errorf("a customer with a different budget gives %v", err)
	}
	f.listFails, f.calls, s.read = true, nil, time.Time{}
	for range 3 {
		if _, err := s.CustomerUsage(t.Context(), "dev/t-0"); err != nil {
			t.Fatal(err)
		}
	}
	if f.count("/customer/list") != 1 || f.count("/customer/info") != 3 {
		t.Errorf("the gateway got %v", f.calls)
	}
}
