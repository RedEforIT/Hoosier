package objstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

type confined struct {
	inner  Store
	prefix string
}

// Confined returns a Store that can only reach keys under prefix. Every key is
// validated and then prefixed in Go, so an application cannot name an object
// outside its own area whatever it passes. prefix is "" (no confinement) or a
// valid prefix ending in "/", such as "apps/forum/".
//
// Keys returned by List have the prefix removed again.
func Confined(inner Store, prefix string) (Store, error) {
	if inner == nil {
		return nil, errors.New("objstore: nil store")
	}
	if prefix != "" {
		if !strings.HasSuffix(prefix, "/") {
			return nil, fmt.Errorf("objstore: confinement prefix %q must end with '/'", prefix)
		}
		if err := ValidPrefix(prefix); err != nil {
			return nil, fmt.Errorf("objstore: confinement prefix %q is not valid", prefix)
		}
	}
	return &confined{inner: inner, prefix: prefix}, nil
}

func (c *confined) full(key string) (string, error) {
	if err := ValidKey(key); err != nil {
		return "", err
	}
	return c.prefix + key, nil
}

func (c *confined) Put(ctx context.Context, key string, data []byte, opts PutOptions) (Info, error) {
	k, err := c.full(key)
	if err != nil {
		return Info{}, err
	}
	return c.inner.Put(ctx, k, data, opts)
}

func (c *confined) Get(ctx context.Context, key string) (*Object, error) {
	k, err := c.full(key)
	if err != nil {
		return nil, err
	}
	return c.inner.Get(ctx, k)
}

func (c *confined) GetIfChanged(ctx context.Context, key, etag string) (*Object, bool, error) {
	k, err := c.full(key)
	if err != nil {
		return nil, false, err
	}
	return c.inner.GetIfChanged(ctx, k, etag)
}

func (c *confined) Head(ctx context.Context, key string) (Info, error) {
	k, err := c.full(key)
	if err != nil {
		return Info{}, err
	}
	return c.inner.Head(ctx, k)
}

func (c *confined) Delete(ctx context.Context, key string) error {
	k, err := c.full(key)
	if err != nil {
		return err
	}
	return c.inner.Delete(ctx, k)
}

func (c *confined) Copy(ctx context.Context, from, to string) (Info, error) {
	f, err := c.full(from)
	if err != nil {
		return Info{}, err
	}
	t, err := c.full(to)
	if err != nil {
		return Info{}, err
	}
	return c.inner.Copy(ctx, f, t)
}

func (c *confined) List(ctx context.Context, prefix string, opts ListOptions) (ListResult, error) {
	if err := ValidPrefix(prefix); err != nil {
		return ListResult{}, err
	}
	if opts.After != "" {
		after, err := c.full(opts.After)
		if err != nil {
			return ListResult{}, err
		}
		opts.After = after
	}
	res, err := c.inner.List(ctx, c.prefix+prefix, opts)
	if err != nil {
		return ListResult{}, err
	}
	out := ListResult{Keys: make([]string, 0, len(res.Keys))}
	for _, k := range res.Keys {
		rel, ok := strings.CutPrefix(k, c.prefix)
		if !ok {
			// The backing store returned something outside the confinement.
			// Never pass it on.
			return ListResult{}, newError(KindError, errors.New("backing store returned a key outside the prefix"))
		}
		out.Keys = append(out.Keys, rel)
	}
	if res.Next != "" {
		rel, ok := strings.CutPrefix(res.Next, c.prefix)
		if !ok {
			return ListResult{}, newError(KindError, errors.New("backing store returned a key outside the prefix"))
		}
		out.Next = rel
	}
	return out, nil
}
