// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/alibaba/open-code-review/internal/llm"
	"github.com/alibaba/open-code-review/internal/telemetry"
)

func main() {
	llm.AppVersion = Version
	os.Exit(run())
}

func run() int {
	ctx := context.Background()
	if telemetry.Init(ctx) {
		defer telemetry.ShutdownWithTimeout(ctx, 5*time.Second)
	}

	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return processExitCode(err)
	}
	return 0
}

func processExitCode(err error) int {
	if err == nil {
		return 0
	}
	// Only `ocr gate` owns codes outside 0/1 (S7). The concrete gate type is
	// matched rather than any ExitCode implementer, because an exec or git
	// failure wrapped into a review error also carries a child status, and that
	// status must not escape as the process status (`review` stays at 0/1, S6).
	var gateErr *gateExitError
	if errors.As(err, &gateErr) {
		return gateErr.ExitCode()
	}
	return 1
}
