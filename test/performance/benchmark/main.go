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

// Command bench is the Tekton Results performance benchmark. It drives
// the real deployed API surface (gRPC for store, REST/gRPC for query) against a
// deterministic, versioned dataset and emits machine-readable JSON reports.
//
// Subcommands:
//
//	bench load  --verify   load the seed dataset through the API and verify counts
//	bench store            replay the watcher write lifecycle over the live range
//	bench query            run the predefined read mix against the seed range
//	bench mixed            run writers (live) and readers (seed) in parallel
//	bench dataset          emit the golden DatasetDefinition (no cluster needed)
//	bench derive           derive an anonymized query-mix spec from access logs
//	bench compare          diff two JSON reports and flag regressions (exit 1)
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/tektoncd/results/test/performance/generator"
	"github.com/tektoncd/results/test/performance/metrics"
	"github.com/tektoncd/results/test/performance/report"
)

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
		Use:           "bench",
		Short:         "Tekton Results performance benchmark",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newLoadCmd(), newStoreCmd(), newQueryCmd(), newMixedCmd(), newDatasetCmd(), newDeriveCmd(), newCompareCmd())
	return root
}

func newStoreCmd() *cobra.Command {
	cfg := &RunConfig{}
	var debug bool
	cmd := &cobra.Command{
		Use:   "store",
		Short: "Benchmark write/ingest by replaying the watcher lifecycle over gRPC",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			clients, err := NewAPIClients(cfg.clientConfig())
			if err != nil {
				return err
			}
			defer func() { _ = clients.Close() }()
			g, err := newGenerator(cfg, storePartition)
			if err != nil {
				return err
			}
			log := &sendLog{}
			m := runIndexed(ctx, cfg.Concurrency, 0, cfg.Count, func(ctx context.Context, index int, m *metrics.MetricSet) {
				inst, err := g.At(index)
				if err != nil {
					m.Observe("generate", 0, err)
					return
				}
				log.add(storeInstance(ctx, clients.GRPC, inst, updateCountFor(index), m))
			})
			if debug {
				if err := printSendLog(log); err != nil {
					return err
				}
				if err := writeSendLog(cfg.OutputPath, log); err != nil {
					return err
				}
			}
			hash, err := contentHash(g)
			if err != nil {
				return err
			}
			return emitReport(ctx, cfg, "store", "grpc", reportExtra{
				datasetHash: hash,
				writeSpace:  g.Config().UIDs.Space.String(),
			}, m.Snapshot())
		},
	}
	bindCommon(cmd, cfg)
	cmd.Flags().BoolVar(&debug, "debug", false, "print the per-instance send log (UIDs, record names, RPC status codes) to stderr")
	return cmd
}

func newQueryCmd() *cobra.Command {
	cfg := &RunConfig{}
	var (
		transport     string
		pageSize      int32
		querySpecPath string
		legacyQueries bool
	)
	cmd := &cobra.Command{
		Use:   "query",
		Short: "Benchmark read/list performance against the seed range",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			clients, err := NewAPIClients(cfg.clientConfig())
			if err != nil {
				return err
			}
			defer func() { _ = clients.Close() }()
			pick, err := listerPicker(transport, clients)
			if err != nil {
				return err
			}
			g, err := newGenerator(cfg, seedPartition)
			if err != nil {
				return err
			}
			namespaces := g.Config().Namespaces
			queries, pageSizes, nsSeq, err := buildQuerySchedule(querySpecPath, legacyQueries, pageSize, len(namespaces))
			if err != nil {
				return err
			}
			queryHash, err := queryScheduleHash(queries, pageSizes, nsSeq)
			if err != nil {
				return err
			}

			read := func(ctx context.Context, workerID, iter int, m *metrics.MetricSet) {
				q := queries[(iter+workerID)%len(queries)]
				ps := pageSizes[(iter+2*workerID)%len(pageSizes)]
				ns := namespaces[nsSeq[(iter+3*workerID)%len(nsSeq)]]
				runQuery(ctx, pick(iter+workerID), q, ns, ps, m)
			}
			var m *metrics.MetricSet
			if cfg.DurationSec > 0 {
				m = runTimed(ctx, cfg.Concurrency, readDuration(cfg), read)
			} else {
				m = runIndexed(ctx, cfg.Concurrency, 0, cfg.Count, func(ctx context.Context, index int, m *metrics.MetricSet) {
					read(ctx, 0, index, m)
				})
			}
			hash, err := contentHash(g)
			if err != nil {
				return err
			}
			return emitReport(ctx, cfg, "query", transport, reportExtra{datasetHash: hash, queryHash: queryHash}, m.Snapshot())
		},
	}
	bindCommon(cmd, cfg)
	cmd.Flags().StringVar(&transport, "transport", "grpc", "query transport: grpc|rest|both")
	cmd.Flags().Int32Var(&pageSize, "page-size", 1000, "list page size (used only with --legacy-queries; otherwise drawn from the spec)")
	cmd.Flags().StringVar(&querySpecPath, "query-spec", "", "query-mix spec file; empty uses the embedded committed spec")
	cmd.Flags().BoolVar(&legacyQueries, "legacy-queries", false, "use the built-in hardcoded query mix instead of the derived spec")
	return cmd
}

func newMixedCmd() *cobra.Command {
	cfg := &RunConfig{}
	var (
		readRatio  int
		writeRatio int
		pageSize   int32
	)
	cmd := &cobra.Command{
		Use:   "mixed",
		Short: "Benchmark parallel store (live range) and query (seed range)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cfg.Concurrency <= 1 {
				return fmt.Errorf("concurrency for mixed mode must be greater than 1")
			}
			ctx := cmd.Context()
			clients, err := NewAPIClients(cfg.clientConfig())
			if err != nil {
				return err
			}
			defer func() { _ = clients.Close() }()
			live, err := newGenerator(cfg, mixedPartition)
			if err != nil {
				return err
			}
			seed, err := newGenerator(cfg, seedPartition)
			if err != nil {
				return err
			}
			m := runMixed(ctx, clients.GRPC, live, seed, mixedParams{
				Concurrency: cfg.Concurrency,
				Duration:    readDuration(cfg),
				ReadRatio:   readRatio,
				WriteRatio:  writeRatio,
				PageSize:    pageSize,
			})
			// Seed hash identifies the preloaded dataset readers hit; writers use
			// the disjoint live partition derived from the same RunConfig.
			hash, err := contentHash(seed)
			if err != nil {
				return err
			}
			return emitReport(ctx, cfg, "mixed", "grpc", reportExtra{
				datasetHash: hash,
				writeSpace:  live.Config().UIDs.Space.String(),
				pageSize:    pageSize,
				readRatio:   readRatio,
				writeRatio:  writeRatio,
			}, m.Snapshot())
		},
	}
	bindCommon(cmd, cfg)
	cmd.Flags().IntVar(&readRatio, "read-ratio", 3, "reader share of the worker budget")
	cmd.Flags().IntVar(&writeRatio, "write-ratio", 1, "writer share of the worker budget")
	cmd.Flags().Int32Var(&pageSize, "page-size", 1000, "list page size")
	return cmd
}

func newLoadCmd() *cobra.Command {
	cfg := &RunConfig{}
	var verify bool
	var debug bool

	cmd := &cobra.Command{
		Use:   "load",
		Short: "Load the seed dataset through the API and optionally verify row counts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			clients, err := NewAPIClients(cfg.clientConfig())
			if err != nil {
				return err
			}
			defer func() { _ = clients.Close() }()
			m, def, log, err := loadSeed(ctx, clients.GRPC, cfg)
			if err != nil {
				return err
			}
			snap := m.Snapshot()
			if debug {
				if err := printSendLog(log); err != nil {
					return err
				}
				if err := writeSendLog(cfg.OutputPath, log); err != nil {
					return err
				}
			}
			if err := emitReport(ctx, cfg, "load", "grpc", reportExtra{
				datasetHash: def.ContentHash,
				seedLoad:    summarizeSeedLoad(log),
			}, snap); err != nil {
				return err
			}
			if verify {
				if err := verifySeed(ctx, grpcLister{c: clients.GRPC}, def); err != nil {
					return fmt.Errorf("seed verification failed: %w", err)
				}
				fmt.Fprintf(os.Stderr, "seed verified: %d PipelineRuns, dataset hash %s\n", def.Count, def.ContentHash)
			}
			return nil
		},
	}
	bindCommon(cmd, cfg)
	cmd.Flags().BoolVar(&verify, "verify", false, "verify record counts against the golden definition after loading")
	cmd.Flags().BoolVar(&debug, "debug", false, "print the per-instance send log (UIDs, record names, RPC status codes) to stderr")
	return cmd
}

func newDatasetCmd() *cobra.Command {
	cfg := &RunConfig{}
	cmd := &cobra.Command{
		Use:   "dataset",
		Short: "Emit the golden DatasetDefinition (no cluster required)",
		RunE: func(_ *cobra.Command, _ []string) error {
			g, err := newGenerator(cfg, seedPartition)
			if err != nil {
				return err
			}
			def, err := g.Definition()
			if err != nil {
				return err
			}
			return withOutput(cfg.OutputPath, func(w io.Writer) error {
				return generator.WriteDefinition(w, def)
			})
		},
	}
	bindCommon(cmd, cfg)
	return cmd
}

// reportExtra carries mode-specific report fields.
type reportExtra struct {
	datasetHash string
	writeSpace  string
	queryHash   string
	pageSize    int32
	readRatio   int
	writeRatio  int
	seedLoad    *report.SeedLoadMetrics
}

// emitReport prints the completed JSON report to stdout and optionally a file.
func emitReport(ctx context.Context, cfg *RunConfig, mode, transport string, extra reportExtra, snap metrics.Snapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	meta := report.CaptureMeta(ctx)
	meta.DatasetVersion = cfg.DatasetVersion
	meta.DatasetHash = extra.datasetHash
	meta.Tier = cfg.Tier
	meta.Mode = mode
	meta.APIServerAddr = cfg.ServerAddress
	meta.DBBackend = cfg.DBBackend
	meta.ServerImage = cfg.ServerImage

	rc := report.Config{
		Count:       cfg.Count,
		Concurrency: cfg.Concurrency,
		DurationSec: cfg.DurationSec,
		Transport:   transport,
		ReadRatio:   extra.readRatio,
		WriteRatio:  extra.writeRatio,
		Dataset:     cfg.Dataset,
		Seed:        cfg.Seed,
		WriteSpace:  extra.writeSpace,
		QueryHash:   extra.queryHash,
		PageSize:    extra.pageSize,
	}
	rep := report.New(meta, rc, snap)
	rep.Metrics.SeedLoad = extra.seedLoad
	if cfg.OutputPath == "" {
		return report.Write(os.Stdout, rep)
	}
	return withOutput(cfg.OutputPath, func(w io.Writer) error {
		return report.Write(io.MultiWriter(w, os.Stdout), rep)
	})
}

// withOutput writes to the requested path, or stdout when no path is set.
func withOutput(path string, write func(io.Writer) error) error {
	if path == "" {
		return write(os.Stdout)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // operator-provided output path
		return fmt.Errorf("creating output directory for %q: %w", path, err)
	}
	f, err := os.Create(path) //nolint:gosec // operator-provided output path
	if err != nil {
		return err
	}
	return errors.Join(write(f), f.Close())
}

func writeSendLog(path string, log *sendLog) error {
	if path == "" {
		return nil
	}
	sidecar := strings.TrimSuffix(path, filepath.Ext(path)) + ".sendlog.json"
	return withOutput(sidecar, log.write)
}

// listerPicker returns a function selecting the transport for a given iteration.
func listerPicker(transport string, clients *APIClients) (func(iter int) lister, error) {
	g := grpcLister{c: clients.GRPC}
	switch transport {
	case "grpc":
		return func(int) lister { return g }, nil
	case "rest":
		return func(int) lister { return clients.REST }, nil
	case "both":
		return func(iter int) lister {
			if iter%2 == 0 {
				return g
			}
			return clients.REST
		}, nil
	default:
		return nil, fmt.Errorf("unknown transport %q (want grpc|rest|both)", transport)
	}
}

// readDuration returns the configured duration; zero selects count-bounded work.
func readDuration(cfg *RunConfig) time.Duration {
	return time.Duration(cfg.DurationSec) * time.Second
}

// printSendLog emits the load or store driver's actual send log to stderr so it
// can be inspected alongside a run's other diagnostics; it's a debugging aid, not
// part of the report contract on stdout.
func printSendLog(log *sendLog) error {
	return log.write(os.Stderr)
}
