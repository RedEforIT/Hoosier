package objstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func confinedPair(t *testing.T) (*Memory, Store, Store) {
	t.Helper()
	mem := NewMemory(0)
	a, err := Confined(mem, "apps/a/")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Confined(mem, "apps/b/")
	if err != nil {
		t.Fatal(err)
	}
	return mem, a, b
}

func TestConfinedIsolation(t *testing.T) {
	mem, a, b := confinedPair(t)
	put(t, a, "x", "from a")

	if _, err := b.Get(bg, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("b read a's object: %v", err)
	}
	if _, err := b.Head(bg, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("b saw a's object: %v", err)
	}
	obj, err := mem.Get(bg, "apps/a/x")
	if err != nil || string(obj.Data) != "from a" {
		t.Fatalf("object is not under the prefix: %v", err)
	}
	if res, _ := b.List(bg, "", ListOptions{}); len(res.Keys) != 0 {
		t.Fatalf("b lists %v", res.Keys)
	}
	res, err := a.List(bg, "", ListOptions{})
	if err != nil || fmt.Sprint(res.Keys) != "[x]" {
		t.Fatalf("a lists %v, %v", res.Keys, err)
	}
	// b deleting "x" must not touch a's object.
	if err := b.Delete(bg, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Get(bg, "x"); err != nil {
		t.Fatalf("b's delete removed a's object: %v", err)
	}
}

func TestConfinedRejectsEscapes(t *testing.T) {
	mem, a, _ := confinedPair(t)
	for _, key := range []string{"../b/x", "a/../../b/x", "/x", "apps/b/x/..", "x/", "a//b", ".."} {
		if _, err := a.Put(bg, key, []byte("evil"), PutOptions{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("Put(%q) = %v, want invalid", key, err)
		}
		if _, err := a.Get(bg, key); !errors.Is(err, ErrInvalid) {
			t.Errorf("Get(%q) = %v, want invalid", key, err)
		}
		if err := a.Delete(bg, key); !errors.Is(err, ErrInvalid) {
			t.Errorf("Delete(%q) = %v, want invalid", key, err)
		}
	}
	put(t, a, "ok", "1")
	if _, err := a.Copy(bg, "ok", "../b/stolen"); !errors.Is(err, ErrInvalid) {
		t.Errorf("Copy out = %v", err)
	}
	if _, err := a.Copy(bg, "../b/x", "ok2"); !errors.Is(err, ErrInvalid) {
		t.Errorf("Copy in = %v", err)
	}
	if _, err := a.List(bg, "../b/", ListOptions{}); !errors.Is(err, ErrInvalid) {
		t.Errorf("List escape = %v", err)
	}
	if _, err := a.List(bg, "", ListOptions{After: "../b/x"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("List After escape = %v", err)
	}
	if n := len(mem.objs); n != 1 {
		t.Fatalf("the store holds %d objects, want only a's one", n)
	}
}

func TestConfinedListStripsPrefix(t *testing.T) {
	_, a, _ := confinedPair(t)
	for _, k := range []string{"img/1", "img/2", "img/3", "doc/1"} {
		put(t, a, k, "x")
	}
	res, err := a.List(bg, "img/", ListOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Keys) != "[img/1 img/2]" || res.Next != "img/2" {
		t.Fatalf("page 1 = %v next %q", res.Keys, res.Next)
	}
	res, err = a.List(bg, "img/", ListOptions{Limit: 2, After: res.Next})
	if err != nil || fmt.Sprint(res.Keys) != "[img/3]" || res.Next != "" {
		t.Fatalf("page 2 = %v next %q, %v", res.Keys, res.Next, err)
	}
}

func TestConfinedSiblingPrefix(t *testing.T) {
	mem := NewMemory(0)
	put(t, mem, "apps/ab/secret", "x")
	put(t, mem, "apps/a/mine", "y")
	a, _ := Confined(mem, "apps/a/")
	res, _ := a.List(bg, "", ListOptions{})
	if fmt.Sprint(res.Keys) != "[mine]" {
		t.Fatalf("listing leaked a sibling prefix: %v", res.Keys)
	}
}

func TestConfinedCopyAndHeadWithinPrefix(t *testing.T) {
	mem, a, _ := confinedPair(t)
	put(t, a, "src", "data")
	if _, err := a.Copy(bg, "src", "dst"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Get(bg, "apps/a/dst"); err != nil {
		t.Fatalf("copy not under the prefix: %v", err)
	}
	if info, err := a.Head(bg, "dst"); err != nil || info.Size != 4 {
		t.Fatalf("Head = %+v, %v", info, err)
	}
	obj, notModified, err := a.GetIfChanged(bg, "dst", mustHead(t, a, "dst").ETag)
	if err != nil || obj != nil || !notModified {
		t.Fatalf("GetIfChanged = %v %v %v", obj, notModified, err)
	}
}

func mustHead(t *testing.T, s Store, key string) Info {
	t.Helper()
	info, err := s.Head(bg, key)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestConfinedConstructor(t *testing.T) {
	mem := NewMemory(0)
	if _, err := Confined(mem, ""); err != nil {
		t.Errorf("empty prefix: %v", err)
	}
	for _, p := range []string{"apps/a", "../", "/apps/", "a//", "a b/"} {
		if _, err := Confined(mem, p); err == nil {
			t.Errorf("Confined(%q) accepted", p)
		}
	}
	if _, err := Confined(nil, "a/"); err == nil {
		t.Error("nil store accepted")
	}
}

// leaky returns keys from outside the confinement, as a broken backend might.
type leaky struct {
	Store
	keys []string
	next string
}

func (l leaky) List(context.Context, string, ListOptions) (ListResult, error) {
	return ListResult{Keys: l.keys, Next: l.next}, nil
}

func TestConfinedDoesNotPassOnForeignKeys(t *testing.T) {
	for _, l := range []leaky{
		{Store: NewMemory(0), keys: []string{"apps/a/ok", "apps/b/secret"}},
		{Store: NewMemory(0), keys: []string{"apps/a/ok"}, next: "other/x"},
	} {
		c, _ := Confined(l, "apps/a/")
		res, err := c.List(bg, "", ListOptions{})
		if KindOf(err) != KindError {
			t.Errorf("err = %v, want kind error", err)
		}
		if len(res.Keys) != 0 || res.Next != "" {
			t.Errorf("foreign key passed on: %+v", res)
		}
	}
}
