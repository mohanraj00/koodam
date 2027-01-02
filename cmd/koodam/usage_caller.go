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

package main

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

// printCallerUsage writes 1 line for each caller in the status of the TenantQuotas with limits for
// their callers. The callers of a tenant keep the order of the status: the highest spend is first.
// It has no total line, because the status does not have each caller.
func printCallerUsage(out, errOut io.Writer, quotas []corev1beta1.TenantQuota, namespace string) error {
	quotas = slices.Clone(quotas)
	slices.SortFunc(quotas, func(a, b corev1beta1.TenantQuota) int {
		return strings.Compare(a.Spec.Tenant, b.Spec.Tenant)
	})
	var lines []string
	var notReady, invalid int
	var more int64
	for i := range quotas {
		q := &quotas[i]
		if q.Spec.Callers == nil {
			continue
		}
		if !meta.IsStatusConditionTrue(q.Status.Conditions, corev1beta1.TenantQuotaReady) {
			notReady++
			continue
		}
		more += max(0, q.Status.CallerCount-int64(len(q.Status.Callers)))
		end := "-"
		if q.Status.PeriodEnd != nil {
			end = q.Status.PeriodEnd.UTC().Format(time.RFC3339)
		}
		for _, c := range q.Status.Callers {
			spend, err := strconv.ParseFloat(c.Spend, 64)
			if err != nil || math.IsNaN(spend) || math.IsInf(spend, 0) {
				invalid++
				continue
			}
			exceeded := "no"
			if c.Exceeded {
				exceeded = exceededYes
			}
			lines = append(lines, fmt.Sprintf("%s\t%s\t%d\t%.4f USD\t%s\t%s\tsource: gateway\n",
				tenantText(q.Spec.Tenant), tenantText(c.Caller), c.Requests, spend, exceeded, end))
		}
	}
	if notReady > 0 {
		_, _ = fmt.Fprintf(errOut, "note: TenantQuotas with callers that are not Ready: %d. The condition Ready has "+
			"the cause. They are not in the table.\n", notReady)
	}
	if invalid > 0 {
		_, _ = fmt.Fprintf(errOut, "note: callers with a spend that is not a number: %d. "+
			"They are not in the table.\n", invalid)
	}
	if more > 0 {
		_, _ = fmt.Fprintf(errOut, "note: callers that are not in the status: %d. The status has the callers with "+
			"the highest spend.\n", more)
	}
	if len(lines) == 0 {
		_, err := fmt.Fprintf(out, "No caller usage in the TenantQuotas of namespace %s.\n", namespace)
		return err
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "TENANT\tCALLER\tREQUESTS\tSPEND\tEXCEEDED\tPERIOD-END\tSOURCE")
	for _, line := range lines {
		_, _ = io.WriteString(w, line)
	}
	return w.Flush()
}
