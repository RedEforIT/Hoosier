package main

import "testing"

func TestSessionSetupRange(t *testing.T) {
	for _, bad := range []int{-1, 0, maxSessionMemoryMiB + 1, 1 << 40} {
		if s, err := sessionSetup(bad); err == nil {
			s.Close()
			t.Errorf("sessionSetup(%d) accepted a value outside 1 to %d", bad, maxSessionMemoryMiB)
		}
	}
	for _, good := range []int{1, defaultSessionMemoryMiB, maxSessionMemoryMiB} {
		s, err := sessionSetup(good)
		if err != nil {
			t.Errorf("sessionSetup(%d): %v", good, err)
			continue
		}
		s.Close()
	}
}

func TestServeRejectsBadSessionMemory(t *testing.T) {
	for _, v := range []string{"0", "-5", "4097", "abc"} {
		if code := run([]string{"serve", "-app", t.TempDir(), "-session-memory-mib", v}); code != 2 {
			t.Errorf("-session-memory-mib %s: exit code %d, want 2", v, code)
		}
	}
}
