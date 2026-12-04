package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

func printStats(ctx context.Context) error {
	if !cacheReady(ctx) {
		return errors.New("cache is not ready")
	}
	budget, err := readGCMaxBytes()
	if err != nil {
		return err
	}
	password, err := loadPassword(rootPasswordEnv, defaultRootFile, false)
	if err != nil {
		return err
	}
	client, err := s3Client(rootUser, password)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	usage, err := cacheUsage(ctx, client)
	if err != nil {
		return err
	}

	total := usage.total()
	fmt.Printf("Cache: %s\nUsage: %s across %s\n", bucket, formatBytes(total.bytes), formatObjectCount(total.objects))
	for _, row := range []struct {
		label string
		size  objectUsage
	}{
		{"NARs", usage.nars},
		{".narinfo", usage.narinfos},
		{"Other", usage.other},
	} {
		fmt.Printf("  %s: %s, %s\n", row.label, formatObjectCount(row.size.objects), formatBytes(row.size.bytes))
	}
	if budget == 0 {
		fmt.Println("GC: disabled")
		return nil
	}
	fmt.Printf("GC: %s / %s (%.1f%% of budget)\n", formatBytes(total.bytes), formatBytes(budget), 100*float64(total.bytes)/float64(budget))
	return printGCReport()
}

func printGCReport() error {
	file, err := os.Open(gcReportPath)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("  Last pass: not available yet")
		return nil
	}
	if err != nil {
		return fmt.Errorf("open GC report: %w", err)
	}
	defer func() { _ = file.Close() }()
	var report gcReport
	if err := json.NewDecoder(file).Decode(&report); err != nil {
		return fmt.Errorf("decode GC report: %w", err)
	}
	age := max(0, time.Since(report.FinishedAt)).Round(time.Second)
	fmt.Printf("  Last pass: %s ago; %s reclaimed; %d NARs pending\n", age, formatBytes(report.ReclaimedBytes), report.PendingNAR)
	fmt.Printf("  Removed: %d .narinfo, %d NARs\n", report.RemovedNarInfo, report.RemovedNAR)
	if report.Skipped {
		fmt.Println("  Skipped: uploads in progress")
	}
	if report.Error != "" {
		fmt.Printf("  Error: %s\n", report.Error)
	}
	return nil
}

func formatBytes(size int64) string {
	const step = 1024
	if size < step {
		return fmt.Sprintf("%d B", size)
	}
	value := float64(size)
	for _, unit := range [...]string{"KiB", "MiB", "GiB", "TiB", "PiB"} {
		value /= step
		if value < step {
			return fmt.Sprintf("%.1f %s", value, unit)
		}
	}
	return fmt.Sprintf("%.1f EiB", value/step)
}

func formatObjectCount(count int64) string {
	if count == 1 {
		return "1 object"
	}
	return fmt.Sprintf("%d objects", count)
}
