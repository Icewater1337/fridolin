package cloud

import (
	"context"
	"io"
	"strings"
)

// Under is the part of store below the folder prefix as a store of its
// own: its keys are relative to that folder.
func Under(store ObjectStore, prefix string) ObjectStore {
	return under{store, strings.TrimSuffix(prefix, "/") + "/"}
}

type under struct {
	store  ObjectStore
	prefix string // ends in "/"
}

func (u under) key(key string) (string, error) {
	if err := ValidKey(key); err != nil {
		return "", err
	}
	return u.prefix + key, nil
}

func (u under) own(info ObjectInfo) ObjectInfo {
	info.Key = strings.TrimPrefix(info.Key, u.prefix)
	return info
}

// Put implements ObjectStore.
func (u under) Put(ctx context.Context, key string, r io.Reader) error {
	k, err := u.key(key)
	if err != nil {
		return err
	}
	return u.store.Put(ctx, k, r)
}

// Get implements ObjectStore.
func (u under) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	k, err := u.key(key)
	if err != nil {
		return nil, err
	}
	return u.store.Get(ctx, k)
}

// Stat implements ObjectStore.
func (u under) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	k, err := u.key(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	info, err := u.store.Stat(ctx, k)
	return u.own(info), err
}

// List implements ObjectStore.
func (u under) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	list, err := u.store.List(ctx, strings.TrimSuffix(u.prefix+prefix, "/"))
	for i := range list {
		list[i] = u.own(list[i])
	}
	return list, err
}

// Delete implements ObjectStore.
func (u under) Delete(ctx context.Context, key string) error {
	k, err := u.key(key)
	if err != nil {
		return err
	}
	return u.store.Delete(ctx, k)
}
