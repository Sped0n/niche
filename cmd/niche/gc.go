package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	minio "github.com/minio/minio-go/v7"
)

const (
	gcReportPath = runtimeDir + "/gc.json"
	gcInterval   = 10 * time.Minute
	gcGrace      = time.Hour
)

type cacheGC struct {
	client   *minio.Client
	maxBytes int64

	// Uploads may run concurrently, but the scan and sweep see a stable bucket.
	writes sync.RWMutex
	// Only GC adds observations. Uploads invalidate them; a restart starts a new grace period.
	orphans sync.Map // NAR key -> time.Time
}

type gcReport struct {
	FinishedAt     time.Time `json:"finished_at"`
	RemovedNarInfo int       `json:"removed_narinfo"`
	RemovedNAR     int       `json:"removed_nar"`
	ReclaimedBytes int64     `json:"reclaimed_bytes"`
	PendingNAR     int       `json:"pending_nar"`
	Skipped        bool      `json:"skipped,omitempty"`
	Error          string    `json:"error,omitempty"`
}

type narGroup struct {
	payload minio.ObjectInfo
	entries []minio.ObjectInfo
	newest  time.Time
}

func readGCMaxBytes() (int64, error) {
	value := os.Getenv("NICHE_CACHE_MAX_GIB")
	if value == "" {
		return 0, nil
	}
	gib, err := strconv.ParseFloat(value, 64)
	bytes := gib * (1 << 30)
	if err != nil || math.IsNaN(bytes) || bytes < 0 || bytes >= 1<<63 || (bytes > 0 && bytes < 1) {
		return 0, errors.New("NICHE_CACHE_MAX_GIB must be zero or a positive size of at least one byte")
	}
	return int64(bytes), nil
}

func (gc *cacheGC) run(ctx context.Context) {
	for ctx.Err() == nil {
		passContext, cancel := context.WithTimeout(ctx, 2*time.Minute)
		var report gcReport
		err := gc.collect(passContext, time.Now, &report)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			report.Error = err.Error()
			log.Printf("cache GC: %v", err)
		}
		report.FinishedAt = time.Now().UTC()
		gc.orphans.Range(func(_, _ any) bool {
			report.PendingNAR++
			return true
		})
		if err := writeGCReport(report); err != nil {
			log.Printf("write GC report: %v", err)
		}
		timer := time.NewTimer(gcInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (gc *cacheGC) collect(ctx context.Context, clock func() time.Time, report *gcReport) error {
	pending := false
	gc.orphans.Range(func(_, _ any) bool {
		pending = true
		return false
	})
	if !pending {
		_, usage, err := cacheUsage(ctx, gc.client)
		if err != nil || usage <= gc.maxBytes {
			return err
		}
	}
	if !gc.writes.TryLock() {
		report.Skipped = true
		return nil
	}
	defer gc.writes.Unlock()

	usage, groups, err := scanNarGroups(ctx, gc.client)
	if err != nil {
		return err
	}
	if usage <= gc.maxBytes && !pending {
		return nil
	}

	now := clock()
	gc.orphans.Range(func(key, _ any) bool {
		if group := groups[key.(string)]; group == nil || len(group.entries) != 0 {
			gc.orphans.Delete(key)
		}
		return true
	})
	// Reserve bytes that an already observed orphan will free. Do not evict more live entries while those bytes are in grace.
	projected := usage
	var candidates []*narGroup
	for key, group := range groups {
		if len(group.entries) != 0 {
			if !group.newest.After(now.Add(-gcGrace)) {
				candidates = append(candidates, group)
			}
			continue
		}
		projected -= group.payload.Size
		firstSeen, _ := gc.orphans.LoadOrStore(key, now)
		if now.Sub(firstSeen.(time.Time)) < gcGrace {
			continue
		}
		if err := gc.client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}); err != nil {
			return fmt.Errorf("remove orphan NAR %q: %w", key, err)
		}
		gc.orphans.Delete(key)
		usage -= group.payload.Size
		report.RemovedNAR++
		report.ReclaimedBytes += group.payload.Size
	}
	if usage <= gc.maxBytes {
		return nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		if left.newest.Equal(right.newest) {
			return left.payload.Key < right.payload.Key
		}
		return left.newest.Before(right.newest)
	})
	target := gc.maxBytes - gc.maxBytes/10
	for _, group := range candidates {
		if projected <= target {
			break
		}
		for _, entry := range group.entries {
			if err := gc.client.RemoveObject(ctx, bucket, entry.Key, minio.RemoveObjectOptions{}); err != nil {
				return fmt.Errorf("remove narinfo %q: %w", entry.Key, err)
			}
			projected -= entry.Size
			report.RemovedNarInfo++
			report.ReclaimedBytes += entry.Size
		}
		// Start the reader grace period only after the last reference has been removed.
		gc.orphans.Store(group.payload.Key, clock())
		projected -= group.payload.Size
	}
	return nil
}

func scanNarGroups(ctx context.Context, client *minio.Client) (int64, map[string]*narGroup, error) {
	var usage int64
	var entries []minio.ObjectInfo
	groups := make(map[string]*narGroup)
	for object := range client.ListObjectsIter(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
		if object.Err != nil {
			return 0, nil, fmt.Errorf("scan cache objects: %w", object.Err)
		}
		usage += object.Size
		switch {
		case narKeyPattern.MatchString(object.Key):
			groups[object.Key] = &narGroup{payload: object, newest: object.LastModified}
		case strings.HasSuffix(object.Key, ".narinfo"):
			entries = append(entries, object)
		}
	}
	for _, entry := range entries {
		nar, err := readNarInfoURL(ctx, client, entry.Key)
		if err != nil {
			return 0, nil, fmt.Errorf("read narinfo %q: %w", entry.Key, err)
		}
		group := groups[nar]
		if group == nil {
			return 0, nil, fmt.Errorf("narinfo %q references missing NAR %q", entry.Key, nar)
		}
		group.entries = append(group.entries, entry)
		if entry.LastModified.After(group.newest) {
			group.newest = entry.LastModified
		}
	}
	return usage, groups, ctx.Err()
}

func readNarInfoURL(ctx context.Context, client *minio.Client, key string) (string, error) {
	object, err := client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return "", err
	}
	defer func() { _ = object.Close() }()
	body, err := io.ReadAll(io.LimitReader(object, maxNarInfoBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxNarInfoBytes {
		return "", errors.New("narinfo exceeds 1 MiB")
	}
	return narInfoURL(body)
}

func writeGCReport(report gcReport) error {
	file, err := os.CreateTemp(filepath.Dir(gcReportPath), ".gc-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	writeErr := json.NewEncoder(file).Encode(report)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), gcReportPath)
}

func printGCReport() error {
	file, err := os.Open(gcReportPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	var report gcReport
	if err := json.NewDecoder(file).Decode(&report); err != nil {
		return err
	}
	fmt.Printf("GC %s: %d narinfo removed, %d NARs removed, %d bytes reclaimed, %d NARs pending\n",
		report.FinishedAt.Format(time.RFC3339), report.RemovedNarInfo, report.RemovedNAR, report.ReclaimedBytes, report.PendingNAR)
	if report.Skipped {
		fmt.Println("GC skipped: uploads in progress")
	}
	if report.Error != "" {
		fmt.Printf("GC error: %s\n", report.Error)
	}
	return nil
}
