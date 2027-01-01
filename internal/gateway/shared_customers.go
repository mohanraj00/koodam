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
	"context"
	"net/http"
	"sync"
	"time"
)

// listRetry is the time with no list read after a list that failed.
const listRetry = 5 * time.Minute

// SharedCustomers is a LiteLLM gateway that reads the spend of all customers in one call. Many
// tenants then share one read, in place of one read for each tenant. If the list has no current
// row of a customer, it reads that customer alone, as LiteLLM does.
type SharedCustomers struct {
	*LiteLLM
	// MaxAge is the maximum age of the shared read. If it is 0, each customer is read alone.
	MaxAge time.Duration

	mu sync.Mutex
	// rows has the customers of the last list with a budget of Koodam.
	rows map[string]customerInfo
	// read is the start of the last list, and retry is the time of the next try after a failure.
	read, retry time.Time
	// changed has the time of the last write to a customer. An older list does not show the write.
	changed map[string]time.Time
}

// CustomerUsage implements Customers.
func (s *SharedCustomers) CustomerUsage(ctx context.Context, id string) (CustomerUsage, error) {
	if info, ok := s.row(ctx, id); ok {
		return s.usage(ctx, id, info)
	}
	return s.LiteLLM.CustomerUsage(ctx, id)
}

// SetCustomer implements Customers.
func (s *SharedCustomers) SetCustomer(ctx context.Context, spec CustomerSpec) error {
	defer s.mark(spec.ID)
	return s.LiteLLM.SetCustomer(ctx, spec)
}

// DeleteCustomer implements Customers.
func (s *SharedCustomers) DeleteCustomer(ctx context.Context, id string) error {
	defer s.mark(id)
	return s.LiteLLM.DeleteCustomer(ctx, id)
}

// mark records a write, also if it failed, because a part of it can be in the gateway.
func (s *SharedCustomers) mark(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = map[string]time.Time{}
	}
	s.changed[id] = time.Now()
}

// row gives back the row of a customer from the shared read. The lock stays during a list, so
// that the other callers wait for it and do not start a second one.
func (s *SharedCustomers) row(ctx context.Context, id string) (customerInfo, bool) {
	if s.MaxAge <= 0 {
		return customerInfo{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now := time.Now(); now.Sub(s.read) >= s.MaxAge {
		if now.Before(s.retry) {
			return customerInfo{}, false
		}
		if err := s.list(ctx, now); err != nil {
			// A gateway can have too many other customers for one answer. Do not ask again at each read.
			if ctx.Err() == nil {
				s.retry = now.Add(listRetry)
			}
			return customerInfo{}, false
		}
	}
	info, ok := s.rows[id]
	return info, ok && s.changed[id].Before(s.read)
}

func (s *SharedCustomers) list(ctx context.Context, start time.Time) error {
	var all []struct {
		ID string `json:"user_id"`
		customerInfo
	}
	if err := s.do(ctx, http.MethodGet, "/customer/list", nil, "", &all); err != nil {
		return err
	}
	rows := make(map[string]customerInfo)
	for _, c := range all {
		if c.BudgetID != nil && *c.BudgetID == customerBudgetID(c.ID) {
			rows[c.ID] = c.customerInfo
		}
	}
	for id, at := range s.changed {
		if at.Before(start) {
			delete(s.changed, id)
		}
	}
	s.rows, s.read = rows, start
	return nil
}
