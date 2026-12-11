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

	// lockWaitTime bounds each blocking query of a waiting Lock; zero means
	// the consul api default (api.DefaultLockWaitTime, 15s). Tests shorten it.
	lockWaitTime time.Duration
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
		return fmt.Errorf("err: %w, unable to ping consul", err)
	}

	s.KV = s.Client.KV()
	s.locks = &lockSet{keys: make(map[string]*keyLock)}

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

// cleanKey normalizes a key or key prefix: no leading, trailing or repeated
// "/", and no "." or ".." elements, so that it cannot climb out of the key
// prefix. The root is "".
func cleanKey(key string) string {
	return strings.Trim(path.Clean("/"+key), "/")
}

// generateKey returns the consul key for key, under the key prefix.
func (s *Storage) generateKey(key string) string {
	// https://www.consul.io/commands/kv/get
	prefix, key := cleanKey(s.Config.KeyPrefix), cleanKey(key)
	switch {
	case prefix == "":
		return key
	case key == "":
		return prefix
	default:
		return prefix + "/" + key
	}
}

// dirPrefix returns the consul key prefix under which the children of key
// (seen as a directory) live. It ends with "/", unless it is "": the root
// of the consul kv store, when no key prefix is configured.
func (s *Storage) dirPrefix(key string) string {
	if k := s.generateKey(key); k != "" {
		return k + "/"
	}
	return ""
}

func queryOptions(ctx context.Context) *api.QueryOptions {
	return (&api.QueryOptions{RequireConsistent: true}).WithContext(ctx)
}

func writeOptions(ctx context.Context) *api.WriteOptions {
	return (&api.WriteOptions{}).WithContext(ctx)
}

// Consul KV has no modification time, so Store records the write time in
// the pair's Flags, an opaque uint64 consul keeps for clients: a 16-bit
// magic number in the high bits, unix milliseconds in the low 48 bits.
// Flags without the magic number (0 for keys stored by earlier versions,
// api.LockFlagValue for consul locks, whatever other writers use) carry no
// known modification time.
const (
	modifiedMagic     = 0xcdca
	modifiedMagicMask = 0xffff << 48
	modifiedTimeMask  = 1<<48 - 1
)

func modifiedFlags(t time.Time) uint64 {
	return modifiedMagic<<48 | uint64(t.UnixMilli())&modifiedTimeMask
}

func modifiedTime(flags uint64) time.Time {
	if flags&modifiedMagicMask != modifiedMagic<<48 {
		return time.Time{}
	}
	return time.UnixMilli(int64(flags & modifiedTimeMask)).UTC()
}

// Store stores the key into consul's kv store
func (s *Storage) Store(ctx context.Context, key string, value []byte) error {
	if cleanKey(key) == "" {
		return fmt.Errorf("unable to store data: empty key: %q", key)
	}
	k := s.generateKey(key)

	kv := &api.KVPair{
		Key:   k,
		Value: value,
		Flags: modifiedFlags(time.Now()),
	}

	if _, err := s.KV.Put(kv, writeOptions(ctx)); err != nil {
		return fmt.Errorf("unable to store data: %w, key: %s", err, k)
	}

	return nil
}

// get returns the pair stored at consul key k, or nil if there is none.
// Consul refuses the empty key, the root, which never holds a value.
func (s *Storage) get(ctx context.Context, k string) (*api.KVPair, error) {
	if k == "" {
		return nil, nil
	}
	kv, _, err := s.KV.Get(k, queryOptions(ctx))
	if err != nil {
		return nil, fmt.Errorf("unable to get data: %w, key: %s", err, k)
	}
	return kv, nil
}

// Load retrieves the value at key.
func (s *Storage) Load(ctx context.Context, key string) ([]byte, error) {
	kv, err := s.get(ctx, s.generateKey(key))
	if err != nil {
		return nil, err
	}

	if kv == nil {
		return nil, fs.ErrNotExist
	}

	return kv.Value, nil
}

// Delete deletes key. If key is a directory (a prefix of other keys), all
// keys under it are deleted too. It is not an error if key does not exist.
// The root, key "", is refused: it would delete everything under the key
// prefix, the locks of other instances included, or without a key prefix
// the whole consul kv store.
func (s *Storage) Delete(ctx context.Context, key string) error {
	if cleanKey(key) == "" {
		return fmt.Errorf("refusing to delete the storage root, key: %q", key)
	}

	k := s.generateKey(key)
	if _, err := s.KV.Delete(k, writeOptions(ctx)); err != nil {
		return fmt.Errorf("unable to delete data: %w, key: %s", err, k)
	}

	if _, err := s.KV.DeleteTree(k+"/", writeOptions(ctx)); err != nil {
		return fmt.Errorf("unable to delete data: %w, key: %s/", err, k)
	}

	return nil
}

// Exists returns true if the key exists either as a directory (prefix to
// other keys) or a file, and there was no error checking.
func (s *Storage) Exists(ctx context.Context, key string) bool {
	kv, err := s.get(ctx, s.generateKey(key))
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
		return nil, fmt.Errorf("unable to list keys: %w, prefix: %s", err, dir)
	}

	if len(keys) == 0 {
		return nil, fs.ErrNotExist
	}

	prefix = cleanKey(prefix)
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
	kv, err := s.get(ctx, s.generateKey(key))
	if err != nil {
		return certmagic.KeyInfo{}, err
	}

	if kv != nil {
		return certmagic.KeyInfo{
			Key:        key,
			Modified:   modifiedTime(kv.Flags),
			Size:       int64(len(kv.Value)),
			IsTerminal: true,
		}, nil
	}

	// Consul has no metadata-only listing, so this fetches the values too.
	// certmagic stats small directories (one ACME account each).
	dir := s.dirPrefix(key)
	pairs, _, err := s.KV.List(dir, queryOptions(ctx))
	if err != nil {
		return certmagic.KeyInfo{}, fmt.Errorf("unable to list data: %w, prefix: %s", err, dir)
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

// lockSet holds the locks of this Storage, by consul key.
type lockSet struct {
	mu   sync.Mutex
	keys map[string]*keyLock
}

// keyLock serializes the goroutines of this Storage on one key: only the
// one holding sem waits for or holds the consul lock, so the consul lock
// recorded here is always that goroutine's, even if its session expired
// meanwhile. The others wait here, without a consul session.
type keyLock struct {
	sem    chan struct{} // a token in it: held by a goroutine of this Storage
	consul *api.Lock     // the consul lock, while held; guarded by lockSet.mu
	refs   int           // goroutines holding or waiting; guarded by lockSet.mu
}

func (ls *lockSet) acquire(k string) *keyLock {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	kl := ls.keys[k]
	if kl == nil {
		kl = &keyLock{sem: make(chan struct{}, 1)}
		ls.keys[k] = kl
	}
	kl.refs++
	return kl
}

func (ls *lockSet) release(k string, kl *keyLock) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	kl.refs--
	if kl.refs == 0 {
		delete(ls.keys, k)
	}
}

// Lock acquires the lock for key, blocking until it is obtained or ctx is
// done. Like any certmagic.Locker, a second Lock of the same key, from this
// instance or another one, blocks until the first is unlocked.
func (s *Storage) Lock(ctx context.Context, key string) error {
	k := s.generateKey(key)
	if cleanKey(key) == "" {
		return fmt.Errorf("unable to lock: empty lock name: %q", key)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("err: %w, unable to lock: %s", err, k)
	}

	kl := s.locks.acquire(k)
	select {
	case kl.sem <- struct{}{}:
	case <-ctx.Done():
		s.locks.release(k, kl)
		return fmt.Errorf("err: %w, unable to lock: %s", ctx.Err(), k)
	}

	lock, err := s.lockConsul(ctx, k)
	if err != nil {
		<-kl.sem
		s.locks.release(k, kl)
		return err
	}

	s.locks.mu.Lock()
	kl.consul = lock
	s.locks.mu.Unlock()

	return nil
}

// lockConsul acquires the consul lock on consul key k.
func (s *Storage) lockConsul(ctx context.Context, k string) (*api.Lock, error) {
	// ctx may have ended while this goroutine waited for its local turn
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("err: %w, unable to lock: %s", err, k)
	}

	lock, err := s.Client.LockOpts(&api.LockOptions{Key: k, LockWaitTime: s.lockWaitTime})
	if err != nil {
		return nil, fmt.Errorf("err: %w, could not create lock for key: %s", err, k)
	}

	// lock.Lock checks its stop channel only between blocking queries, which
	// last up to the lock wait time, so wait for it here instead to return as
	// soon as ctx is done.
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
		return nil, fmt.Errorf("err: %w, unable to lock: %s", ctx.Err(), k)
	}

	if res.err != nil {
		return nil, fmt.Errorf("err: %w, unable to lock: %s", res.err, k)
	}

	if res.lostCh == nil {
		return nil, fmt.Errorf("unable to lock: %s", k)
	}

	return lock, nil
}

// Unlock releases the lock for key. It is an error to unlock a key this
// instance does not hold.
func (s *Storage) Unlock(ctx context.Context, key string) error {
	k := s.generateKey(key)

	s.locks.mu.Lock()
	kl := s.locks.keys[k]
	var lock *api.Lock
	if kl != nil {
		lock, kl.consul = kl.consul, nil
	}
	s.locks.mu.Unlock()

	if lock == nil {
		return fmt.Errorf("lock key: %s not found", k)
	}

	// Release in consul before letting the next goroutine of this instance
	// go for it. Even when the release fails, the consul api stops renewing
	// and destroys the lock's session, so consul frees the lock on its own.
	err := lock.Unlock()
	<-kl.sem
	s.locks.release(k, kl)

	if err != nil {
		return fmt.Errorf("unable to unlock: %w, key: %s", err, k)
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
