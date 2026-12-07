package fsutil

import (
	"errors"
	"testing"
)

func TestFreeDiskSpace(t *testing.T) {
	free, err := FreeDiskSpace(".")
	if err != nil {
		t.Fatalf("FreeDiskSpace failed: %v", err)
	}
	if free == 0 {
		t.Errorf("expected free space > 0, got %d", free)
	}

	orig := StatfsFreeFunc
	defer func() { StatfsFreeFunc = orig }()

	StatfsFreeFunc = func(path string) (uint64, error) {
		return 123456789, nil
	}
	got, err := FreeDiskSpace("/any/path")
	if err != nil || got != 123456789 {
		t.Fatalf("expected 123456789, got %d (err: %v)", got, err)
	}

	StatfsFreeFunc = func(path string) (uint64, error) {
		return 0, errors.New("disk error")
	}
	_, err = FreeDiskSpace("/any/path")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestDiskSpace(t *testing.T) {
	st, err := DiskSpace(".")
	if err != nil {
		t.Fatalf("DiskSpace failed: %v", err)
	}
	if st.Total == 0 || st.Free == 0 {
		t.Errorf("expected non-zero Total and Free, got %+v", st)
	}

	orig := StatfsFunc
	defer func() { StatfsFunc = orig }()

	StatfsFunc = func(path string) (DiskStats, error) {
		return DiskStats{Total: 1000, Free: 400}, nil
	}
	got, err := DiskSpace("/any/path")
	if err != nil || got.Total != 1000 || got.Free != 400 {
		t.Fatalf("expected {1000, 400}, got %+v (err: %v)", got, err)
	}

	StatfsFunc = func(path string) (DiskStats, error) {
		return DiskStats{}, errors.New("statfs error")
	}
	_, err = DiskSpace("/any/path")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}
