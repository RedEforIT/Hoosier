package objstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

var bg = context.Background()

func put(t *testing.T, s Store, key, body string) Info {
	t.Helper()
	info, err := s.Put(bg, key, []byte(body), PutOptions{})
	if err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
	return info
}

func TestMemoryRoundTrip(t *testing.T) {
	m := NewMemory(0)
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	m.SetClock(func() time.Time { return at })

	info, err := m.Put(bg, "docs/a.txt", []byte("hello"), PutOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 5 || info.ContentType != "text/plain" || info.ETag == "" || !info.Modified.Equal(at) {
		t.Fatalf("info = %+v", info)
	}
	obj, err := m.Get(bg, "docs/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(obj.Data) != "hello" || obj.Info != info {
		t.Fatalf("obj = %+v data %q", obj.Info, obj.Data)
	}
	head, err := m.Head(bg, "docs/a.txt")
	if err != nil || head != info {
		t.Fatalf("Head = %+v, %v", head, err)
	}

	again := put(t, m, "docs/b.txt", "hello")
	if again.ETag != info.ETag {
		t.Error("same bytes should give the same ETag")
	}
	if again.ContentType != DefaultContentType {
		t.Errorf("default content type = %q", again.ContentType)
	}
	if other := put(t, m, "docs/c.txt", "hellp"); other.ETag == info.ETag {
		t.Error("different bytes gave the same ETag")
	}
}

func TestMemoryPutCopiesInput(t *testing.T) {
	m := NewMemory(0)
	src := []byte("original")
	if _, err := m.Put(bg, "k", src, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	copy(src, "XXXXXXXX")
	obj, _ := m.Get(bg, "k")
	if string(obj.Data) != "original" {
		t.Fatalf("stored data changed with the caller's buffer: %q", obj.Data)
	}
}

func TestMemoryNotFound(t *testing.T) {
	m := NewMemory(0)
	if _, err := m.Get(bg, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get = %v", err)
	}
	if _, err := m.Head(bg, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Head = %v", err)
	}
	if _, err := m.Copy(bg, "nope", "other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Copy = %v", err)
	}
	if err := m.Delete(bg, "nope"); err != nil {
		t.Errorf("Delete of a missing key = %v, want nil", err)
	}
	if KindOf(ErrNotFound) != KindNotFound {
		t.Error("KindOf(ErrNotFound)")
	}
}

func TestMemoryGetIfChanged(t *testing.T) {
	m := NewMemory(0)
	info := put(t, m, "k", "v1")
	obj, notModified, err := m.GetIfChanged(bg, "k", info.ETag)
	if err != nil || obj != nil || !notModified {
		t.Fatalf("matching etag: %v %v %v", obj, notModified, err)
	}
	put(t, m, "k", "v2")
	obj, notModified, err = m.GetIfChanged(bg, "k", info.ETag)
	if err != nil || notModified || obj == nil || string(obj.Data) != "v2" {
		t.Fatalf("stale etag: %v %v %v", obj, notModified, err)
	}
	if obj, notModified, _ = m.GetIfChanged(bg, "k", ""); notModified || obj == nil {
		t.Error("empty etag must return the object")
	}
	if _, _, err := m.GetIfChanged(bg, "missing", "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing = %v", err)
	}
}

func TestMemoryInvalidArguments(t *testing.T) {
	m := NewMemory(0)
	if _, err := m.Put(bg, "../x", nil, PutOptions{}); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad key = %v", err)
	}
	if _, err := m.Put(bg, "k", nil, PutOptions{ContentType: "text/plain\r\nX: 1"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad content type = %v", err)
	}
	if _, err := m.Get(bg, "a//b"); !errors.Is(err, ErrInvalid) {
		t.Errorf("Get bad key = %v", err)
	}
	if _, err := m.List(bg, "/x", ListOptions{}); !errors.Is(err, ErrInvalid) {
		t.Errorf("List bad prefix = %v", err)
	}
	if _, err := m.List(bg, "", ListOptions{After: "a/"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("List bad After = %v", err)
	}
	if len(m.objs) != 0 {
		t.Error("an invalid call stored something")
	}
}

func TestMemoryEmptyObject(t *testing.T) {
	m := NewMemory(0)
	info := put(t, m, "empty", "")
	if info.Size != 0 {
		t.Fatalf("size = %d", info.Size)
	}
	obj, err := m.Get(bg, "empty")
	if err != nil || len(obj.Data) != 0 {
		t.Fatalf("Get = %v, %v", obj, err)
	}
}

func TestMemoryBudget(t *testing.T) {
	m := NewMemory(1000)
	put(t, m, "a", string(make([]byte, 500))) // costs 500 + 1 + 256 = 757
	if _, err := m.Put(bg, "b", make([]byte, 500), PutOptions{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("second put = %v, want too_large", err)
	}
	if _, err := m.Get(bg, "a"); err != nil {
		t.Fatalf("first object lost after a refused put: %v", err)
	}
	// Replacing with something bigger than the budget leaves the old one.
	if _, err := m.Put(bg, "a", make([]byte, 900), PutOptions{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize replace = %v", err)
	}
	if obj, _ := m.Get(bg, "a"); obj == nil || obj.Size != 500 {
		t.Fatal("old object not kept after a refused replace")
	}
	// Replacing with a smaller one frees budget.
	put(t, m, "a", string(make([]byte, 100)))
	// Delete frees budget.
	if err := m.Delete(bg, "a"); err != nil {
		t.Fatal(err)
	}
	put(t, m, "b", string(make([]byte, 500)))
	if m.used != entryCost("b", 500) {
		t.Fatalf("used = %d, want %d", m.used, entryCost("b", 500))
	}
}

func TestMemoryCopy(t *testing.T) {
	m := NewMemory(0)
	if _, err := m.Put(bg, "src", []byte("data"), PutOptions{ContentType: "image/png"}); err != nil {
		t.Fatal(err)
	}
	info, err := m.Copy(bg, "src", "dst")
	if err != nil {
		t.Fatal(err)
	}
	if info.ContentType != "image/png" || info.Size != 4 {
		t.Fatalf("copy info = %+v", info)
	}
	put(t, m, "src", "changed")
	dst, _ := m.Get(bg, "dst")
	if string(dst.Data) != "data" {
		t.Fatalf("copy changed with its source: %q", dst.Data)
	}
	if _, err := m.Copy(bg, "src", "src"); err != nil {
		t.Errorf("copy onto itself: %v", err)
	}
	if _, err := m.Copy(bg, "src", "../bad"); !errors.Is(err, ErrInvalid) {
		t.Errorf("copy to bad key = %v", err)
	}
}

func TestMemoryList(t *testing.T) {
	m := NewMemory(0)
	for _, k := range []string{"b/2", "a/1", "b/1", "c", "a/2"} {
		put(t, m, k, "x")
	}
	res, err := m.List(bg, "", ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a/1", "a/2", "b/1", "b/2", "c"}
	if fmt.Sprint(res.Keys) != fmt.Sprint(want) || res.Next != "" {
		t.Fatalf("all = %v next %q", res.Keys, res.Next)
	}
	res, _ = m.List(bg, "b/", ListOptions{})
	if fmt.Sprint(res.Keys) != "[b/1 b/2]" {
		t.Fatalf("prefix b/ = %v", res.Keys)
	}
	res, _ = m.List(bg, "a/", ListOptions{After: "a/1"})
	if fmt.Sprint(res.Keys) != "[a/2]" {
		t.Fatalf("after = %v", res.Keys)
	}
	res, _ = m.List(bg, "", ListOptions{Limit: 2})
	if fmt.Sprint(res.Keys) != "[a/1 a/2]" || res.Next != "a/2" {
		t.Fatalf("page 1 = %v next %q", res.Keys, res.Next)
	}
	res, _ = m.List(bg, "", ListOptions{Limit: 2, After: res.Next})
	if fmt.Sprint(res.Keys) != "[b/1 b/2]" || res.Next != "b/2" {
		t.Fatalf("page 2 = %v next %q", res.Keys, res.Next)
	}
	res, _ = m.List(bg, "", ListOptions{Limit: 2, After: res.Next})
	if fmt.Sprint(res.Keys) != "[c]" || res.Next != "" {
		t.Fatalf("page 3 = %v next %q", res.Keys, res.Next)
	}
	if res, _ = m.List(bg, "zzz", ListOptions{}); len(res.Keys) != 0 {
		t.Fatalf("no match = %v", res.Keys)
	}
}

func TestMemoryListDefaultLimit(t *testing.T) {
	m := NewMemory(0)
	for i := 0; i < DefaultListLimit+50; i++ {
		put(t, m, fmt.Sprintf("k%04d", i), "x")
	}
	res, _ := m.List(bg, "", ListOptions{})
	if len(res.Keys) != DefaultListLimit || res.Next == "" {
		t.Fatalf("got %d keys, next %q", len(res.Keys), res.Next)
	}
	if listLimit(10*MaxListLimit) != MaxListLimit || listLimit(-1) != DefaultListLimit {
		t.Error("listLimit bounds")
	}
}

func TestMemoryEndedContext(t *testing.T) {
	m := NewMemory(0)
	canceled, cancel := context.WithCancel(bg)
	cancel()
	if _, err := m.Put(canceled, "k", []byte("x"), PutOptions{}); KindOf(err) != KindCanceled {
		t.Errorf("canceled Put = %v", err)
	}
	expired, cancel2 := context.WithDeadline(bg, time.Now().Add(-time.Second))
	defer cancel2()
	if _, err := m.Get(expired, "k"); KindOf(err) != KindTimeout {
		t.Errorf("expired Get = %v", err)
	}
	if len(m.objs) != 0 {
		t.Error("a canceled Put stored something")
	}
}

func TestKindOf(t *testing.T) {
	if KindOf(nil) != "" {
		t.Error("nil")
	}
	if KindOf(errors.New("boom")) != KindError {
		t.Error("plain error")
	}
	if KindOf(context.DeadlineExceeded) != KindTimeout || KindOf(context.Canceled) != KindCanceled {
		t.Error("context errors")
	}
	wrapped := fmt.Errorf("wrapped: %w", newError(KindDenied, errors.New("secret detail")))
	if KindOf(wrapped) != KindDenied {
		t.Error("wrapped")
	}
	if got := newError(KindDenied, errors.New("secret detail")).Error(); got != "objstore: denied" {
		t.Errorf("Error() = %q leaks detail", got)
	}
}

func TestMemoryConcurrent(t *testing.T) {
	m := NewMemory(0)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				key := fmt.Sprintf("g%d/k%d", g, i%20)
				body := bytes.Repeat([]byte{byte(g)}, i%50)
				if _, err := m.Put(bg, key, body, PutOptions{}); err != nil {
					t.Error(err)
					return
				}
				_, _ = m.Get(bg, key)
				_, _ = m.List(bg, fmt.Sprintf("g%d/", g), ListOptions{})
				if i%3 == 0 {
					_ = m.Delete(bg, key)
				}
				_, _ = m.Copy(bg, key, key+"-copy")
			}
		}(g)
	}
	wg.Wait()

	m.mu.Lock()
	defer m.mu.Unlock()
	var sum int64
	for k, o := range m.objs {
		sum += entryCost(k, len(o.data))
	}
	if sum != m.used {
		t.Fatalf("accounting drifted: sum %d, used %d", sum, m.used)
	}
}
