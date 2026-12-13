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

// The start-guard command is the first init container of the App, Agent and Workspace pods. It
// ends when the NetworkPolicy of the pod is active, so no container of the user starts before it.
// It sends no data: it only opens and closes connections to the egress proxy.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/mohanraj00/koodam/internal/startguard"
)

func main() {
	permitted := flag.String("permitted", "", "The address of the egress proxy that the policy permits.")
	forbidden := flag.String("forbidden", "", "The address of the egress proxy that the policy forbids.")
	result := flag.String("result", "/dev/termination-log", "The file that gets the reason of a failure.")
	flag.Parse()
	if *permitted == "" || *forbidden == "" {
		fmt.Fprintln(os.Stderr, "--permitted and --forbidden are necessary")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	err := startguard.Wait(ctx, startguard.Config{Permitted: *permitted, Forbidden: *forbidden, Log: os.Stdout,
		Connect: func(ctx context.Context, addr string) error {
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return err
			}
			return c.Close()
		}})
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, "start-guard:", err)
	if errors.Is(err, startguard.ErrOpen) {
		_ = os.WriteFile(*result, []byte(err.Error()), 0o600)
		os.Exit(startguard.ExitOpen)
	}
	os.Exit(1)
}
