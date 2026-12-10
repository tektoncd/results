/*
Copyright 2026 The Tekton Authors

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
	"os"

	"github.com/spf13/cobra"

	comparepkg "github.com/tektoncd/results/test/performance/compare"
)

func newCompareCmd() *cobra.Command {
	var benchmarkPath, compliancePath string
	cmd := &cobra.Command{
		Use:   "compare",
		Short: "Require matching passing compliance evidence for a benchmark report",
		RunE: func(_ *cobra.Command, _ []string) error {
			benchmarkFile, err := os.Open(benchmarkPath) // #nosec G304 -- explicit CLI input
			if err != nil {
				return fmt.Errorf("opening benchmark report: %w", err)
			}
			defer func() { _ = benchmarkFile.Close() }()
			complianceFile, err := os.Open(compliancePath) // #nosec G304 -- explicit CLI input
			if err != nil {
				return fmt.Errorf("opening compliance report: %w", err)
			}
			defer func() { _ = complianceFile.Close() }()
			if err := comparepkg.Validate(benchmarkFile, complianceFile); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(os.Stdout, "benchmark report has matching passing compliance evidence"); err != nil {
				return fmt.Errorf("writing comparison result: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&benchmarkPath, "benchmark", "", "benchmark JSON report to accept")
	cmd.Flags().StringVar(&compliancePath, "compliance", "", "matching compliance JSON report")
	_ = cmd.MarkFlagRequired("benchmark")
	_ = cmd.MarkFlagRequired("compliance")
	return cmd
}
