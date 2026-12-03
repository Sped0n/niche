package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	minio "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func TestGarbageCollection(t *testing.T) {
	endpoint := os.Getenv("NICHE_GC_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("run python3 -m unittest tests.test_gc to start a disposable Silo instance")
	}
	host, _, err := net.SplitHostPort(endpoint)
	password := os.Getenv("NICHE_GC_TEST_PASSWORD")
	if err != nil || host != "127.0.0.1" || password == "" {
		t.Fatal("GC test requires a disposable loopback Silo instance and test password")
	}
	client, err := minio.New(endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(rootUser, password, ""),
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	const retention = time.Hour
	const oldNAR, newNAR = "nar/old.nar.xz", "nar/znew.nar.xz"
	payload := strings.Repeat("N", 8192)
	oldInfo, newInfo := "URL: "+oldNAR+"\nFileSize: 1\n", "URL: "+newNAR+"\nFileSize: 1\n"
	put := func(key, body string) time.Time {
		t.Helper()
		_, uploadErr := client.PutObject(ctx, bucket, key, strings.NewReader(body), int64(len(body)), minio.PutObjectOptions{})
		if uploadErr != nil {
			t.Fatal(uploadErr)
		}
		object, statErr := client.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
		if statErr != nil {
			t.Fatal(statErr)
		}
		return object.LastModified
	}
	checkObject := func(key string, present bool) {
		t.Helper()
		_, statErr := client.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
		if (present && statErr != nil) || (!present && minio.ToErrorResponse(statErr).StatusCode != http.StatusNotFound) {
			t.Fatalf("stat %s: expected present=%v, got %v", key, present, statErr)
		}
	}

	put(oldNAR, payload)
	firstWritten := put("first.narinfo", oldInfo)
	// Separate the writes by more than the one-second resolution of StatObject timestamps.
	time.Sleep(time.Until(firstWritten.Add(2 * time.Second)))
	secondWritten := put("second.narinfo", oldInfo)
	put(newNAR, payload)
	put("fresh.narinfo", newInfo)

	gc := &cacheGC{client: client, maxBytes: 10_737}
	sweep := func(at time.Time) {
		t.Helper()
		if collectErr := gc.collect(ctx, func() time.Time { return at }, &gcReport{}); collectErr != nil {
			t.Fatal(collectErr)
		}
	}
	sweep(firstWritten.Add(retention + time.Second))
	checkObject("first.narinfo", true)
	checkObject("second.narinfo", true)
	checkObject(oldNAR, true)

	evictedAt := secondWritten.Add(retention + time.Second)
	sweep(evictedAt)
	checkObject("first.narinfo", false)
	checkObject("second.narinfo", false)
	checkObject(oldNAR, true)
	checkObject("fresh.narinfo", true)
	checkObject(newNAR, true)

	sweep(evictedAt.Add(retention - time.Second))
	checkObject(oldNAR, true)
	sweep(evictedAt.Add(retention))
	checkObject(oldNAR, false)
	checkObject("fresh.narinfo", true)
	checkObject(newNAR, true)
}
