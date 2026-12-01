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

// Command compliance verifies the correctness and completeness of a deployed
// Tekton Results API against generated benchmark golden answers.
package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	compliancereport "github.com/tektoncd/results/test/compliance/report"
	"github.com/tektoncd/results/test/performance/apiclient"
	performancereport "github.com/tektoncd/results/test/performance/report"
)

var errComplianceFailed = errors.New("one or more compliance checks failed")

type runConfig struct {
	ServerAddress          string
	ServerName             string
	CertFile               string
	TokenFile              string
	Tier                   string
	GoldenFiles            []string
	SendLogs               []string
	BenchmarkExpectedCodes []string
	WriteExpectedCodes     []string
	PageSizes              []int
	BenchmarkReport        string
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return newRootCmd().ExecuteContext(ctx)
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "compliance",
		Short:         "Verify Tekton Results correctness against benchmark golden answers",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newRunCmd())
	return root
}

func newRunCmd() *cobra.Command {
	cfg := &runConfig{}
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run compliance checks against a deployed API",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCompliance(cmd.Context(), cfg)
		},
	}

	f := cmd.Flags()
	f.StringVar(&cfg.ServerAddress, "against", envOr("API_SERVER_ADDR", "https://localhost:8080"), "Results API server address (env API_SERVER_ADDR)")
	f.StringVar(&cfg.ServerName, "server-name", envOr("API_SERVER_NAME", "tekton-results-api-service.tekton-pipelines.svc.cluster.local"), "TLS server name (env API_SERVER_NAME)")
	f.StringVar(&cfg.CertFile, "cert", os.Getenv("SSL_CERT_FILE"), "CA certificate used to verify the API server (env SSL_CERT_FILE)")
	f.StringVar(&cfg.TokenFile, "token", os.Getenv("SA_TOKEN_FILE"), "service-account bearer-token file (env SA_TOKEN_FILE)")
	f.StringVar(&cfg.Tier, "tier", "tier1", "environment tier recorded in the report")
	f.StringSliceVar(&cfg.GoldenFiles, "golden", []string{"test/compliance/golden/seed-small-v5.json"}, "generated dataset definition; repeat for seed and live definitions")
	f.StringSliceVar(&cfg.SendLogs, "send-log", nil, "benchmark send log; repeat when validating multiple write runs")
	f.StringSliceVar(&cfg.BenchmarkExpectedCodes, "expected-benchmark-rpc-code", nil, "expected non-OK gRPC code in the complete benchmark report; repeat for each expected error")
	f.StringSliceVar(&cfg.WriteExpectedCodes, "expected-write-rpc-code", nil, "expected non-OK gRPC code in the write send log; repeat for each expected error")
	f.IntSliceVar(&cfg.PageSizes, "page-sizes", []int{1, 7, 100}, "page sizes used for pagination integrity checks")
	f.StringVar(&cfg.BenchmarkReport, "benchmark-report", "", "exact benchmark JSON report this compliance run validates")
	return cmd
}

func runCompliance(ctx context.Context, cfg *runConfig) error {
	if len(cfg.SendLogs) == 0 {
		return fmt.Errorf("at least one --send-log is required to validate the write error budget")
	}
	if cfg.BenchmarkReport == "" {
		return fmt.Errorf("--benchmark-report is required to bind compliance evidence to a benchmark run")
	}
	pageSizes := make([]int32, len(cfg.PageSizes))
	for i, size := range cfg.PageSizes {
		if size <= 0 || size > math.MaxInt32 {
			return fmt.Errorf("page size must be between 1 and %d, got %d", math.MaxInt32, size)
		}
		pageSizes[i] = int32(size)
	}

	definitions, err := loadDefinitions(cfg.GoldenFiles)
	if err != nil {
		return err
	}
	benchmark, benchmarkDigest, err := loadBenchmarkEvidence(cfg.BenchmarkReport, definitions, cfg.Tier, cfg.BenchmarkExpectedCodes)
	if err != nil {
		return err
	}
	sendLog, err := loadSendLogs(cfg.SendLogs)
	if err != nil {
		return err
	}
	if err := validateSendLogCoverage(benchmark.Meta.Mode, definitions, sendLog); err != nil {
		return fmt.Errorf("validating send-log coverage: %w", err)
	}
	expected, err := buildExpected(definitions, sendLog)
	if err != nil {
		return fmt.Errorf("building expected dataset: %w", err)
	}

	clients, err := apiclient.New(apiclient.Config{
		ServerAddress: cfg.ServerAddress,
		ServerName:    cfg.ServerName,
		CertFile:      cfg.CertFile,
		TokenFile:     cfg.TokenFile,
	})
	if err != nil {
		return err
	}
	defer func() { _ = clients.Close() }()

	started := time.Now()
	checks := make([]checkResult, 0, 11)
	checks = append(checks, checkSendLog(expected, cfg.WriteExpectedCodes))
	checks = append(checks, checkIngest(ctx, clients.GRPC, expected))
	checks = append(checks, checkQueries(ctx, clients.GRPC, expected)...)
	checks = append(checks, checkPagination(ctx, clients.GRPC, expected, pageSizes))
	checks = append(checks, checkErrors(ctx, clients.GRPC, clients.REST, expected)...)

	meta := performancereport.CaptureMeta(ctx)
	meta.DatasetVersion = benchmark.Meta.DatasetVersion
	meta.DatasetHash = benchmark.Meta.DatasetHash
	meta.Tier = benchmark.Meta.Tier
	meta.Mode = "compliance"
	meta.APIServerAddr = cfg.ServerAddress
	meta.StartedAt = started.UTC().Format(time.RFC3339)
	meta.DurationMS = time.Since(started).Milliseconds()

	report := compliancereport.New(meta, benchmarkDigest, compliancereport.Config{
		GoldenFiles:            cfg.GoldenFiles,
		SendLogs:               cfg.SendLogs,
		BenchmarkExpectedCodes: cfg.BenchmarkExpectedCodes,
		WriteExpectedCodes:     cfg.WriteExpectedCodes,
		PageSizes:              pageSizes,
	}, checks)
	if err := compliancereport.Write(os.Stdout, report); err != nil {
		return fmt.Errorf("writing compliance report: %w", err)
	}
	if !report.Passed {
		return errComplianceFailed
	}
	return nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
