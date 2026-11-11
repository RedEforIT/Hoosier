package luaapi

import (
	"context"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/cpupool"
)

// These measure the Go side of password hashing (argon2id plus the CPU pool),
// not the Lua call. Run with:
//
//	go test -run '^$' -bench Password -benchmem -cpu 1,4,8 ./internal/luaapi/
//
// The pool is the default one (256 MiB budget, 64 MiB per hash), so on a
// machine with many cores at most four hashes run at once; -cpu above that
// shows the pool queueing, not more throughput.
func benchModule() *passwordModule {
	return &passwordModule{pool: cpupool.Default(), params: DefaultPasswordParams}
}

func BenchmarkPasswordHash(b *testing.B) {
	m := benchModule()
	j := &passwordJob{hash: true, pw: []byte("correct horse battery staple")}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := m.run(context.Background(), j); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPasswordVerify(b *testing.B) {
	m := benchModule()
	pw := []byte("correct horse battery staple")
	out, err := m.run(context.Background(), &passwordJob{hash: true, pw: pw})
	if err != nil {
		b.Fatal(err)
	}
	ph, ok := parsePasswordHash(out.(passwordResult).encoded)
	if !ok {
		b.Fatal("own hash does not parse")
	}
	j := &passwordJob{pw: pw, ph: ph}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := m.run(context.Background(), j); err != nil {
			b.Fatal(err)
		}
	}
}

// Many callers at once, as under login load. A caller that finds the wait
// queue full gets ErrBusy and is skipped; with RunParallel's goroutines (one
// per core) the queue (4 per slot) rarely fills, so ns/op is the interesting
// number: it should be about one hash time divided by the pool's slots.
func BenchmarkPasswordHashParallel(b *testing.B) {
	m := benchModule()
	j := &passwordJob{hash: true, pw: []byte("correct horse battery staple")}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := m.run(context.Background(), j); err != nil && err != cpupool.ErrBusy {
				b.Error(err)
				return
			}
		}
	})
}
