package job_test

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/dinhdkhoa/printbot/internal/job"
)

func TestStoreLifecycleAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := job.NewStore(time.Hour, func() time.Time { return now })

	rawPDF := []byte("%PDF-1.4-raw")
	j, err := store.Create(-1001, 42, "invoice.pdf", rawPDF)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if j.ID == "" {
		t.Fatal("expected non-empty job ID")
	}
	if j.Mode != job.ModeA4 {
		t.Fatalf("default Mode = %q, want %q", j.Mode, job.ModeA4)
	}
	if !bytes.Equal(j.RawPDFBytes, rawPDF) || !bytes.Equal(j.PDFBytes, rawPDF) {
		t.Fatalf("expected RawPDFBytes and PDFBytes to equal rawPDF")
	}

	store.SetPreviewMsgID(j.ID, 777)

	labelPDF := []byte("%PDF-1.4-label")
	updated, err := store.SetMode(j.ID, job.ModeLabel, labelPDF)
	if err != nil {
		t.Fatalf("SetMode(label): %v", err)
	}
	if updated.Mode != job.ModeLabel {
		t.Fatalf("Mode = %q, want %q", updated.Mode, job.ModeLabel)
	}
	if !bytes.Equal(updated.PDFBytes, labelPDF) {
		t.Fatalf("PDFBytes not updated to labelPDF")
	}
	if !bytes.Equal(updated.RawPDFBytes, rawPDF) {
		t.Fatalf("RawPDFBytes mutated")
	}

	// Switching back to A4 restores RawPDFBytes even if outputPDF is nil.
	updated, err = store.SetMode(j.ID, job.ModeA4, nil)
	if err != nil {
		t.Fatalf("SetMode(a4): %v", err)
	}
	if updated.Mode != job.ModeA4 || !bytes.Equal(updated.PDFBytes, rawPDF) {
		t.Fatalf("expected ModeA4 with RawPDFBytes restored, got mode=%q", updated.Mode)
	}

	got, err := store.Get(j.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.PreviewMsgID != 777 || got.FileName != "invoice.pdf" {
		t.Fatalf("unexpected job: %+v", got)
	}
	if !bytes.Equal(got.LabelPDFBytes, labelPDF) {
		t.Fatalf("expected cached LabelPDFBytes to be preserved")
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
	if _, err := store.SetMode(j.ID, job.ModeLabel, labelPDF); !errors.Is(err, job.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after pruned expiry, got %v", err)
	}

	if _, err := store.Get("nonexistent"); !errors.Is(err, job.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
