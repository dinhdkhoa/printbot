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

func TestStoreSetOptionsRespectsTTLAndPrinted(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := job.NewStore(time.Hour, func() time.Time { return now })

	j, err := store.Create(-1001, 42, "photo.jpg", []byte("%PDF-1.4-a4"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if j.Copies != 1 || j.Duplex {
		t.Fatalf("default options = (copies=%d, duplex=%v), want (1, false)", j.Copies, j.Duplex)
	}

	updated, err := store.SetOptions(j.ID, 2, true)
	if err != nil {
		t.Fatalf("SetOptions(2, true): %v", err)
	}
	if updated.Copies != 2 || !updated.Duplex {
		t.Fatalf("updated options = (copies=%d, duplex=%v), want (2, true)", updated.Copies, updated.Duplex)
	}

	// Invalid copies must fail without mutating existing options.
	if _, err := store.SetOptions(j.ID, 4, false); err == nil {
		t.Fatal("expected error for copies=4")
	}
	if _, err := store.SetOptions(j.ID, 0, false); err == nil {
		t.Fatal("expected error for copies=0")
	}
	got, err := store.Get(j.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Copies != 2 || !got.Duplex {
		t.Fatalf("options mutated after invalid SetOptions: %+v", got)
	}

	// Printed jobs cannot change options.
	if err := store.MarkPrinted(j.ID); err != nil {
		t.Fatalf("MarkPrinted: %v", err)
	}
	if _, err := store.SetOptions(j.ID, 3, false); !errors.Is(err, job.ErrAlreadyPrinted) {
		t.Fatalf("expected ErrAlreadyPrinted, got %v", err)
	}

	// Expiry check on another job.
	j2, err := store.Create(-1001, 42, "doc.pdf", []byte("%PDF-1.4-doc"))
	if err != nil {
		t.Fatalf("Create j2: %v", err)
	}
	now = now.Add(61 * time.Minute)
	if _, err := store.SetOptions(j2.ID, 3, true); !errors.Is(err, job.ErrExpired) {
		t.Fatalf("expected ErrExpired, got %v", err)
	}
}
