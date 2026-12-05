package main

import (
	"errors"
	"testing"
)

type fakeFile struct {
	syncErr, closeErr error
	synced, closed    bool
}

func (f *fakeFile) Sync() error  { f.synced = true; return f.syncErr }
func (f *fakeFile) Close() error { f.closed = true; return f.closeErr }

func TestFinishExport(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name       string
		f          fakeFile
		sync       bool
		in         error
		wantErr    error
		wantSynced bool
	}{
		{"ok", fakeFile{}, true, nil, nil, true},
		{"sync fails", fakeFile{syncErr: boom}, true, nil, boom, true},
		{"close fails", fakeFile{closeErr: boom}, true, nil, boom, true},
		{"export failed", fakeFile{}, true, boom, boom, false},
		{"not a regular file", fakeFile{syncErr: boom}, false, nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := finishExport(&tt.f, tt.sync, tt.in)
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if !tt.f.closed || tt.f.synced != tt.wantSynced {
				t.Fatalf("closed=%v synced=%v", tt.f.closed, tt.f.synced)
			}
		})
	}
}
