package job_test

import (
	"errors"
	"testing"
	"time"

	"github.com/dinhdkhoa/printbot/internal/job"
)

func TestStoreLifecycleAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := job.NewStore(time.Hour, func() time.Time { return now })

	j, err := store.Create(-1001, 42, "invoice.pdf", []byte("%PDF-1.4"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if j.ID == "" {
		t.Fatal("expected non-empty job ID")
	}

	store.SetPreviewMsgID(j.ID, 777)

	got, err := store.Get(j.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.PreviewMsgID != 777 || got.FileName != "invoice.pdf" {
		t.Fatalf("unexpected job: %+v", got)
	}

	if err := store.MarkPrinted(j.ID); err != nil {
		t.Fatalf("MarkPrinted: %v", err)
	}
	got, err = store.Get(j.ID)
	if err != nil {
		t.Fatalf("Get after MarkPrinted: %v", err)
	}
	if !got.Printed {
		t.Fatal("expected Printed=true")
	}

	// Advance past TTL
	now = now.Add(61 * time.Minute)
	if _, err := store.Get(j.ID); !errors.Is(err, job.ErrExpired) {
		t.Fatalf("expected ErrExpired, got %v", err)
	}

	if _, err := store.Get("nonexistent"); !errors.Is(err, job.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
