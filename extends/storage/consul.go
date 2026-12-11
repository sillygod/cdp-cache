package mystorage

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/certmagic"
	"github.com/hashicorp/consul/api"
)

func init() {
	caddy.RegisterModule(Storage{})
}

// Storage implements the certmagic storage's interface
// This holds the consul client and kv store
type Storage struct {
	Client *api.Client
	locks  *lockSet
	KV     *api.KV
	Config *Config
}

// CaddyModule returns the Caddy module information
func (Storage) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "caddy.storage.consul",
		New: func() caddy.Module { return new(Storage) },
	}
}

// CertMagicStorage transforms storage to certmagic.Storage
func (s *Storage) CertMagicStorage() (certmagic.Storage, error) {
	return s, nil
}

// Provision initializes the storage
func (s *Storage) Provision(ctx caddy.Context) error {
	if s.Config == nil {
		s.Config = getDefaultConfig()
	}

	config := api.DefaultConfig()
	config.Address = s.Config.Addr
	config.Token = s.Config.Token

	client, err := api.NewClient(config)
	if err != nil {
		return err
	}

	s.Client = client
	if _, err := s.Client.Agent().NodeName(); err != nil {
		return fmt.Errorf("err: %s, unable to ping consul", err.Error())
	}

	s.KV = s.Client.KV()
	s.locks = &lockSet{locks: make(map[string]*api.Lock)}

	return nil
}

// Validate checks the resource is set up correctly
func (s *Storage) Validate() error {
	return nil
}

// Cleanup releases the holding resources
func (s *Storage) Cleanup() error {
	return nil
}

func (s *Storage) generateKey(key string) string {
	// https://www.consul.io/commands/kv/get
	return path.Join(s.Config.KeyPrefix, key)
}

// dirPrefix returns the consul key prefix under which the children of key
// (seen as a directory) live. It always ends with "/" unless it is empty,
// which happens only for the root when no key prefix is configured.
func (s *Storage) dirPrefix(key string) string {
	k := s.generateKey(key)
	if k == "" || k == "." {
		return ""
	}
	return k + "/"
}

func queryOptions(ctx context.Context) *api.QueryOptions {
	return (&api.QueryOptions{RequireConsistent: true}).WithContext(ctx)
}

func writeOptions(ctx context.Context) *api.WriteOptions {
	return (&api.WriteOptions{}).WithContext(ctx)
}

// Consul KV has no modification time, so Store records the write time as
// unix nanoseconds in the pair's Flags, an opaque uint64 consul keeps for
// clients. Keys written before this (Flags 0) and consul lock entries
// (Flags api.LockFlagValue) have no known modification time.
func modifiedFlags(t time.Time) uint64 {
	return uint64(t.UnixNano())
}

func modifiedTime(flags uint64) time.Time {
	if flags == 0 || flags == api.LockFlagValue {
		return time.Time{}
	}
	return time.Unix(0, int64(flags))
}

// Store stores the key into consul's kv store
func (s *Storage) Store(ctx context.Context, key string, value []byte) error {
	kv := &api.KVPair{
		Key:   s.generateKey(key),
		Value: value,
		Flags: modifiedFlags(time.Now()),
	}

	if _, err := s.KV.Put(kv, writeOptions(ctx)); err != nil {
		return fmt.Errorf("unable to store data: %s, key: %s", err.Error(), key)
	}

	return nil
}

// Load retrieves the value at key.
func (s *Storage) Load(ctx context.Context, key string) ([]byte, error) {
	kv, _, err := s.KV.Get(s.generateKey(key), queryOptions(ctx))
	if err != nil {
		return nil, fmt.Errorf("unable to get data: %s, key: %s", err.Error(), s.generateKey(key))
	}

	if kv == nil {
		return nil, fs.ErrNotExist
	}

	return kv.Value, nil
}

// Delete deletes key. If key is a directory (a prefix of other keys), all
// keys under it are deleted too. It is not an error if key does not exist.
func (s *Storage) Delete(ctx context.Context, key string) error {
	if _, err := s.KV.Delete(s.generateKey(key), writeOptions(ctx)); err != nil {
		return fmt.Errorf("unable to delete data: %s, key: %s", err.Error(), s.generateKey(key))
	}

	// never DeleteTree("") : that would wipe the whole consul kv store
	if dir := s.dirPrefix(key); dir != "" {
		if _, err := s.KV.DeleteTree(dir, writeOptions(ctx)); err != nil {
			return fmt.Errorf("unable to delete data: %s, key: %s", err.Error(), dir)
		}
	}

	return nil
}

// Exists returns true if the key exists either as a directory (prefix to
// other keys) or a file, and there was no error checking.
func (s *Storage) Exists(ctx context.Context, key string) bool {
	kv, _, err := s.KV.Get(s.generateKey(key), queryOptions(ctx))
	if err != nil {
		return false
	}
	if kv != nil {
		return true
	}

	keys, _, err := s.KV.Keys(s.dirPrefix(key), "/", queryOptions(ctx))
	return err == nil && len(keys) > 0
}

// List returns all keys in the given path, as keys that can be passed back
// to the other methods (without the configured key prefix). If recursive is
// false, only the direct children of prefix are listed, files and
// directories alike; if it is true, the whole tree under prefix is walked
// and directories are listed along with the files, as certmagic's
// FileStorage does.
func (s *Storage) List(ctx context.Context, prefix string, recursive bool) ([]string, error) {
	dir := s.dirPrefix(prefix)

	separator := "/"
	if recursive {
		separator = ""
	}

	keys, _, err := s.KV.Keys(dir, separator, queryOptions(ctx))
	if err != nil {
		return nil, fmt.Errorf("unable to list keys: %s, prefix: %s", err.Error(), dir)
	}

	if len(keys) == 0 {
		return nil, fs.ErrNotExist
	}

	seen := map[string]struct{}{}
	for _, key := range keys {
		// with a separator, consul returns directories as "dir/"
		rel := strings.TrimSuffix(strings.TrimPrefix(key, dir), "/")
		if rel == "" {
			continue
		}

		parts := strings.Split(rel, "/")
		if !recursive {
			parts = parts[:1]
		}
		// add the key and, when recursive, every directory above it
		for i := range parts {
			seen[path.Join(prefix, path.Join(parts[:i+1]...))] = struct{}{}
		}
	}

	resultKeys := make([]string, 0, len(seen))
	for key := range seen {
		resultKeys = append(resultKeys, key)
	}
	sort.Strings(resultKeys)

	return resultKeys, nil
}

// Stat returns information about key. A key holding a value is a file
// (IsTerminal true); a key that only prefixes other keys is a directory
// (IsTerminal false), whose Modified is the latest one among its files.
func (s *Storage) Stat(ctx context.Context, key string) (certmagic.KeyInfo, error) {
	kv, _, err := s.KV.Get(s.generateKey(key), queryOptions(ctx))
	if err != nil {
		return certmagic.KeyInfo{}, fmt.Errorf("unable to get data: %s, key: %s", err.Error(), s.generateKey(key))
	}

	if kv != nil {
		return certmagic.KeyInfo{
			Key:        key,
			Modified:   modifiedTime(kv.Flags),
			Size:       int64(len(kv.Value)),
			IsTerminal: true,
		}, nil
	}

	dir := s.dirPrefix(key)
	pairs, _, err := s.KV.List(dir, queryOptions(ctx))
	if err != nil {
		return certmagic.KeyInfo{}, fmt.Errorf("unable to list data: %s, prefix: %s", err.Error(), dir)
	}

	if len(pairs) == 0 {
		return certmagic.KeyInfo{}, fs.ErrNotExist
	}

	info := certmagic.KeyInfo{Key: key, IsTerminal: false}
	for _, pair := range pairs {
		if t := modifiedTime(pair.Flags); t.After(info.Modified) {
			info.Modified = t
		}
	}

	return info, nil
}

// lockSet holds the consul locks this Storage has acquired, by name.
type lockSet struct {
	mu    sync.Mutex
	locks map[string]*api.Lock
}

// Lock acquires the lock for key, blocking until it is obtained or ctx is
// done. Like any certmagic.Locker, a second Lock of the same key, from this
// instance or another one, blocks until the first is unlocked.
func (s *Storage) Lock(ctx context.Context, key string) error {
	lock, err := s.Client.LockKey(s.generateKey(key))
	if err != nil {
		return fmt.Errorf("err: %s, could not create lock for key: %s", err.Error(), s.generateKey(key))
	}

	// lock.Lock checks its stop channel only between blocking queries, which
	// last up to api.DefaultLockWaitTime (15s), so wait for it here instead
	// to return as soon as ctx is done.
	type result struct {
		lostCh <-chan struct{}
		err    error
	}
	stopCh := make(chan struct{})
	resCh := make(chan result, 1)
	go func() {
		lostCh, err := lock.Lock(stopCh)
		resCh <- result{lostCh, err}
	}()

	var res result
	select {
	case res = <-resCh:
	case <-ctx.Done():
		close(stopCh)
		// When lock.Lock gives up it destroys the session it created; if it
		// got the lock just before it saw stopCh, release it.
		go func() {
			if res := <-resCh; res.err == nil && res.lostCh != nil {
				_ = lock.Unlock()
			}
		}()
		return fmt.Errorf("err: %w, unable to lock: %s", ctx.Err(), s.generateKey(key))
	}

	if res.err != nil {
		return fmt.Errorf("err: %s, unable to lock: %s", res.err.Error(), s.generateKey(key))
	}

	if res.lostCh == nil {
		return fmt.Errorf("unable to lock: %s", s.generateKey(key))
	}

	s.locks.mu.Lock()
	s.locks.locks[key] = lock
	s.locks.mu.Unlock()

	return nil
}

// Unlock releases the lock for key. It is an error to unlock a key this
// instance does not hold.
func (s *Storage) Unlock(ctx context.Context, key string) error {
	// Forget the lock before releasing it in consul: once released, another
	// Lock of the same key in this instance may acquire it and record its own.
	s.locks.mu.Lock()
	lock, exists := s.locks.locks[key]
	delete(s.locks.locks, key)
	s.locks.mu.Unlock()

	if !exists {
		return fmt.Errorf("lock key: %s not found", s.generateKey(key))
	}

	// Even when the release fails, the consul api stops renewing and
	// destroys the lock's session, so consul frees the lock on its own.
	if err := lock.Unlock(); err != nil {
		return fmt.Errorf("unable to unlock: %s, key: %s", err.Error(), s.generateKey(key))
	}

	return nil
}

var (
	_ caddy.Provisioner      = (*Storage)(nil)
	_ caddy.CleanerUpper     = (*Storage)(nil)
	_ caddy.Validator        = (*Storage)(nil)
	_ certmagic.Storage      = (*Storage)(nil)
	_ certmagic.Locker       = (*Storage)(nil)
	_ caddy.StorageConverter = (*Storage)(nil)
)
