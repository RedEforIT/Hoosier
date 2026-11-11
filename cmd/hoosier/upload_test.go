package main

import "testing"

func TestUploadSetup(t *testing.T) {
	b, err := uploadSetup(defaultUploadMemoryMiB)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(defaultUploadMemoryMiB) << 20; b.Limit() != want {
		t.Errorf("default budget = %d bytes, want %d", b.Limit(), want)
	}
	if _, err := uploadSetup(1); err != nil {
		t.Errorf("1 MiB: %v", err)
	}
	if _, err := uploadSetup(maxUploadMemoryMiB); err != nil {
		t.Errorf("the maximum: %v", err)
	}
	for _, bad := range []int64{0, -1, maxUploadMemoryMiB + 1} {
		if _, err := uploadSetup(bad); err == nil {
			t.Errorf("-upload-memory-mib %d was accepted", bad)
		}
	}
}

func TestServeRejectsBadUploadMemory(t *testing.T) {
	for _, v := range []string{"0", "-5", "70000"} {
		if code := run([]string{"serve", "-app", "x", "-upload-memory-mib", v}); code != 2 {
			t.Errorf("-upload-memory-mib %s: exit code %d, want 2", v, code)
		}
	}
}
