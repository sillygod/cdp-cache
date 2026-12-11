package mystorage

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"path"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/certmagic"
	"github.com/hashicorp/consul/api"
	"github.com/ory/dockertest/v3"
	"github.com/stretchr/testify/suite"
)

type StorageConsulTestSuite struct {
	suite.Suite
	pool     *dockertest.Pool
	resource *dockertest.Resource
	sg       *Storage
	sg2      *Storage
}

func (suite *StorageConsulTestSuite) initConsulSg(port string) error {
	h := httpcaddyfile.Helper{
		Dispenser: caddyfile.NewTestDispenser(fmt.Sprintf(`
		{
			storage consul {
				addr "localhost:%s"
				key_prefix "caddy_https"
			}
		}
		`, port)),
	}
	suite.sg = new(Storage)
	suite.sg2 = new(Storage)

	if err := suite.sg.UnmarshalCaddyfile(h.Dispenser); err != nil {
		return err
	}

	if err := suite.sg.Provision(caddy.Context{}); err != nil {
		return err
	}

	h.Dispenser.Reset()
	if err := suite.sg2.UnmarshalCaddyfile(h.Dispenser); err != nil {
		return err
	}

	if err := suite.sg2.Provision(caddy.Context{}); err != nil {
		return err
	}

	return nil
}

func (suite *StorageConsulTestSuite) SetupSuite() {
	pool, err := dockertest.NewPool("")
	if err != nil {
		log.Fatal(err)
	}

	consulVersion := "1.9.5"
	resource, err := pool.Run("consul", consulVersion, []string{})
	if err != nil {
		log.Fatal(err)
	}

	suite.pool = pool
	suite.resource = resource
	port := resource.GetPort("8500/tcp")

	suite.pool.Retry(func() error {
		return suite.initConsulSg(port)
	})

}

// SetupTest gives every test an empty key space.
func (suite *StorageConsulTestSuite) SetupTest() {
	_, err := suite.sg.KV.DeleteTree(suite.sg.Config.KeyPrefix+"/", nil)
	suite.Require().NoError(err)
}

func (suite *StorageConsulTestSuite) TearDownSuite() {
	if err := suite.pool.Purge(suite.resource); err != nil {
		log.Fatal(err)
	}
}

func (suite *StorageConsulTestSuite) store(keys ...string) {
	for _, key := range keys {
		suite.Require().NoError(suite.sg.Store(context.Background(), key, []byte(`OOOK`)))
	}
}

func (suite *StorageConsulTestSuite) TestStore() {

	testData := []string{"hi", "hi/people"}
	ctx := context.Background()

	for _, data := range testData {
		err := suite.sg.Store(ctx, data, []byte(`OOOK`))
		suite.Nil(err)
	}

	// "hi" is both a file and a directory; listing it gives its children
	res, err := suite.sg.List(ctx, "hi", true)
	suite.Nil(err)
	suite.Equal([]string{"hi/people"}, res)

	res, err = suite.sg.List(ctx, "", false)
	suite.Nil(err)
	suite.Equal([]string{"hi"}, res)
}

func (suite *StorageConsulTestSuite) TestLoad() {
	ctx := context.Background()
	err := suite.sg.Store(ctx, "hi", []byte(`OOOK`))
	suite.Nil(err)
	value, err := suite.sg.Load(ctx, "hi")
	suite.Nil(err)

	suite.Equal([]byte(`OOOK`), value)

	_, err = suite.sg.Load(ctx, "nope")
	suite.ErrorIs(err, fs.ErrNotExist)
}

func (suite *StorageConsulTestSuite) TestDelete() {
	ctx := context.Background()
	err := suite.sg.Store(ctx, "hi", []byte(`OOOK`))
	suite.Nil(err)
	err = suite.sg.Delete(ctx, "hi")
	suite.Nil(err)
	exists := suite.sg.Exists(ctx, "hi")
	suite.False(exists)
}

func (suite *StorageConsulTestSuite) TestDeleteMissingKey() {
	suite.NoError(suite.sg.Delete(context.Background(), "never/stored"))
}

func (suite *StorageConsulTestSuite) TestDeleteDirectory() {
	ctx := context.Background()
	suite.store("site/a.crt", "site/sub/b.key", "sitemap", "other/c")

	suite.NoError(suite.sg.Delete(ctx, "site"))

	suite.False(suite.sg.Exists(ctx, "site"))
	suite.False(suite.sg.Exists(ctx, "site/a.crt"))
	suite.False(suite.sg.Exists(ctx, "site/sub/b.key"))
	// keys that merely share the name prefix are not in the directory
	suite.True(suite.sg.Exists(ctx, "sitemap"))
	suite.True(suite.sg.Exists(ctx, "other/c"))
}

func (suite *StorageConsulTestSuite) TestStat() {
	ctx := context.Background()
	err := suite.sg.Store(ctx, "hi", []byte(`OOOK`))
	suite.Nil(err)
	info, err := suite.sg.Stat(ctx, "hi")
	suite.Nil(err)
	suite.Equal("hi", info.Key)
}

func (suite *StorageConsulTestSuite) TestStatFile() {
	ctx := context.Background()
	before := time.Now()
	suite.Require().NoError(suite.sg.Store(ctx, "certs/example.com/example.com.crt", []byte(`12345`)))
	after := time.Now()

	info, err := suite.sg.Stat(ctx, "certs/example.com/example.com.crt")
	suite.Require().NoError(err)
	suite.Equal("certs/example.com/example.com.crt", info.Key)
	suite.True(info.IsTerminal)
	suite.Equal(int64(5), info.Size)
	suite.False(info.Modified.Before(before), "modified %v before %v", info.Modified, before)
	suite.False(info.Modified.After(after), "modified %v after %v", info.Modified, after)
}

func (suite *StorageConsulTestSuite) TestStatDirectory() {
	ctx := context.Background()
	suite.store("certs/example.com/example.com.crt")
	time.Sleep(5 * time.Millisecond)
	suite.store("certs/example.com/example.com.key")

	newest, err := suite.sg.Stat(ctx, "certs/example.com/example.com.key")
	suite.Require().NoError(err)

	for _, dir := range []string{"certs/example.com", "certs", ""} {
		info, err := suite.sg.Stat(ctx, dir)
		suite.Require().NoError(err, dir)
		suite.Equal(dir, info.Key)
		suite.False(info.IsTerminal, dir)
		suite.Equal(int64(0), info.Size, dir)
		suite.True(newest.Modified.Equal(info.Modified), "%s: modified %v, want %v", dir, info.Modified, newest.Modified)
	}
}

func (suite *StorageConsulTestSuite) TestStatMissingKey() {
	ctx := context.Background()
	suite.store("certs/example.com/example.com.crt")

	// "cert" prefixes "certs" as a string but is not a key nor a directory
	for _, key := range []string{"nope", "cert", "certs/example.com/missing"} {
		_, err := suite.sg.Stat(ctx, key)
		suite.ErrorIs(err, fs.ErrNotExist, key)
	}
}

// Data written by earlier versions of this module carries no timestamp.
func (suite *StorageConsulTestSuite) TestStatLegacyKey() {
	ctx := context.Background()
	_, err := suite.sg.KV.Put(&api.KVPair{Key: suite.sg.generateKey("old/file"), Value: []byte(`abc`)}, nil)
	suite.Require().NoError(err)

	info, err := suite.sg.Stat(ctx, "old/file")
	suite.Require().NoError(err)
	suite.True(info.IsTerminal)
	suite.Equal(int64(3), info.Size)
	suite.True(info.Modified.IsZero())

	value, err := suite.sg.Load(ctx, "old/file")
	suite.NoError(err)
	suite.Equal([]byte(`abc`), value)

	info, err = suite.sg.Stat(ctx, "old")
	suite.Require().NoError(err)
	suite.False(info.IsTerminal)
	suite.True(info.Modified.IsZero())
}

func (suite *StorageConsulTestSuite) TestList() {
	ctx := context.Background()
	err := suite.sg.Store(ctx, "example.com", []byte(`OOOK`))
	suite.Nil(err)

	err = suite.sg.Store(ctx, "example.com/xx.crt", []byte(`OOOK`))
	suite.Nil(err)

	err = suite.sg.Store(ctx, "example.com/xx.csr", []byte(`OOOK`))
	suite.Nil(err)

	keys, err := suite.sg.List(ctx, "example.com", true)
	suite.Nil(err)
	suite.Equal([]string{"example.com/xx.crt", "example.com/xx.csr"}, keys)
}

func (suite *StorageConsulTestSuite) TestListNonRecursive() {
	ctx := context.Background()
	suite.store(
		"acme/ca/users/a@example.com/a.json",
		"acme/ca/users/a@example.com/a.key",
		"acme/ca/users/b@example.com/b.json",
		"acme/ca/users/.DS_Store",
		"acme/ca/usersX/not-a-child",
	)

	keys, err := suite.sg.List(ctx, "acme/ca/users", false)
	suite.Require().NoError(err)
	suite.Equal([]string{
		"acme/ca/users/.DS_Store",
		"acme/ca/users/a@example.com",
		"acme/ca/users/b@example.com",
	}, keys)

	// every listed key is usable with the other methods
	for _, key := range keys {
		suite.True(suite.sg.Exists(ctx, key), key)
		_, err := suite.sg.Stat(ctx, key)
		suite.NoError(err, key)
	}
}

func (suite *StorageConsulTestSuite) TestListRecursive() {
	ctx := context.Background()
	suite.store(
		"acme/ca/users/a@example.com/a.json",
		"acme/ca/users/a@example.com/a.key",
		"acme/ca/users/.DS_Store",
		"acme/ca/usersX/not-a-child",
	)

	keys, err := suite.sg.List(ctx, "acme/ca", true)
	suite.Require().NoError(err)
	suite.Equal([]string{
		"acme/ca/users",
		"acme/ca/users/.DS_Store",
		"acme/ca/users/a@example.com",
		"acme/ca/users/a@example.com/a.json",
		"acme/ca/users/a@example.com/a.key",
		"acme/ca/usersX",
		"acme/ca/usersX/not-a-child",
	}, keys)

	for _, key := range keys {
		suite.True(suite.sg.Exists(ctx, key), key)
	}
}

func (suite *StorageConsulTestSuite) TestListMissing() {
	suite.store("acme/ca/users/a@example.com/a.json")

	_, err := suite.sg.List(context.Background(), "acme/ca/user", false)
	suite.ErrorIs(err, fs.ErrNotExist)
}

func (suite *StorageConsulTestSuite) TestExist() {
	ctx := context.Background()
	err := suite.sg.Store(ctx, "hi", []byte(`OOOK`))
	suite.Nil(err)
	exists := suite.sg.Exists(ctx, "hi")
	suite.True(exists)
}

func (suite *StorageConsulTestSuite) TestExistsDirectory() {
	ctx := context.Background()
	suite.store("certs/example.com/example.com.crt")

	suite.True(suite.sg.Exists(ctx, "certs"))
	suite.True(suite.sg.Exists(ctx, "certs/example.com"))
	suite.False(suite.sg.Exists(ctx, "cert"))
	suite.False(suite.sg.Exists(ctx, "certs/example"))
}

// mostRecentAccount does what certmagic's (unexported)
// ACMEIssuer.mostRecentAccountEmail does with a Storage in v0.25.6: list the
// account folders, drop files, pick the most recently modified folder.
func mostRecentAccount(ctx context.Context, s certmagic.Storage, usersPrefix string) (string, bool) {
	accountList, err := s.List(ctx, usersPrefix, false)
	if err != nil || len(accountList) == 0 {
		return "", false
	}
	stats := make(map[string]certmagic.KeyInfo)
	for i := 0; i < len(accountList); i++ {
		u := accountList[i]
		keyInfo, err := s.Stat(ctx, u)
		if err != nil {
			continue
		}
		if keyInfo.IsTerminal {
			accountList = append(accountList[:i], accountList[i+1:]...)
			i--
			continue
		}
		stats[u] = keyInfo
	}
	sort.Slice(accountList, func(i, j int) bool {
		return stats[accountList[j]].Modified.Before(stats[accountList[i]].Modified)
	})
	if len(accountList) == 0 {
		return "", false
	}
	return path.Base(accountList[0]), true
}

func (suite *StorageConsulTestSuite) TestMostRecentAccount() {
	ctx := context.Background()
	users := "acme/acme.invalid-directory/users"

	suite.store(users + "/old@example.com/old.json")
	time.Sleep(5 * time.Millisecond)
	suite.store(users + "/new@example.com/new.json")
	time.Sleep(5 * time.Millisecond)
	// newest of all, but a file: it must not be taken for an account
	suite.store(users + "/.DS_Store")

	email, ok := mostRecentAccount(ctx, suite.sg, users)
	suite.True(ok)
	suite.Equal("new@example.com", email)

	// updating the older account makes it the most recent one
	time.Sleep(5 * time.Millisecond)
	suite.store(users + "/old@example.com/old.key")
	email, ok = mostRecentAccount(ctx, suite.sg, users)
	suite.True(ok)
	suite.Equal("old@example.com", email)
}

// certmagic looks an ACME account up by its key: List the users folder, then
// Load each account's private key. The CA is unreachable, so if the stored
// account is not found the lookup fails instead of falling back to the CA.
func (suite *StorageConsulTestSuite) TestCertmagicFindsStoredAccount() {
	ctx := context.Background()
	users := "acme/acme.invalid-directory/users"

	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	suite.Require().NoError(err)
	keyPEM, err := certmagic.PEMEncodePrivateKey(privateKey)
	suite.Require().NoError(err)

	suite.Require().NoError(suite.sg.Store(ctx, users+"/me@example.com/me.key", keyPEM))
	suite.Require().NoError(suite.sg.Store(ctx, users+"/me@example.com/me.json",
		[]byte(`{"status":"valid","contact":["mailto:me@example.com"],"location":"https://acme.invalid/acct/1"}`)))

	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return nil, nil },
	})
	defer cache.Stop()
	cfg := certmagic.New(cache, certmagic.Config{Storage: suite.sg})
	issuer := certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{CA: "https://acme.invalid/directory"})

	account, err := issuer.GetAccount(ctx, keyPEM)
	suite.Require().NoError(err)
	suite.Equal("https://acme.invalid/acct/1", account.Location)
	suite.Equal([]string{"mailto:me@example.com"}, account.Contact)
}

func (suite *StorageConsulTestSuite) TestLockUnlock() {
	ctx := context.Background()
	err := suite.sg.Lock(ctx, "example.com/lock")
	suite.Nil(err)

	ch := make(chan struct{})

	go func() {
		err := suite.sg2.Lock(ctx, "example.com/lock")
		suite.Nil(err)

		err = suite.sg2.Unlock(ctx, "example.com/lock")
		suite.Nil(err)
		ch <- struct{}{}
	}()

	err = suite.sg.Unlock(ctx, "example.com/lock")

	suite.Nil(err)
	<-ch

}

func (suite *StorageConsulTestSuite) sessions() int {
	sessions, _, err := suite.sg.Client.Session().List(nil)
	suite.Require().NoError(err)
	return len(sessions)
}

// Lock and Unlock of the same key from many goroutines, on two instances:
// only one holds the lock at a time. Run with -race.
func (suite *StorageConsulTestSuite) TestLockConcurrent() {
	ctx := context.Background()
	const key = "example.com/concurrent"
	const perInstance = 4

	var holders, maxHolders, done int32
	var wg sync.WaitGroup
	for _, sg := range []*Storage{suite.sg, suite.sg2} {
		for i := 0; i < perInstance; i++ {
			wg.Add(1)
			go func(sg *Storage) {
				defer wg.Done()
				if err := sg.Lock(ctx, key); err != nil {
					suite.T().Errorf("lock: %v", err)
					return
				}
				n := atomic.AddInt32(&holders, 1)
				for {
					m := atomic.LoadInt32(&maxHolders)
					if n <= m || atomic.CompareAndSwapInt32(&maxHolders, m, n) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				atomic.AddInt32(&holders, -1)
				atomic.AddInt32(&done, 1)
				if err := sg.Unlock(ctx, key); err != nil {
					suite.T().Errorf("unlock: %v", err)
				}
			}(sg)
		}
	}
	wg.Wait()

	suite.Equal(int32(2*perInstance), done)
	suite.Equal(int32(1), maxHolders)
	suite.Empty(suite.sg.locks.locks)
	suite.Empty(suite.sg2.locks.locks)
	suite.Eventually(func() bool { return suite.sessions() == 0 }, 5*time.Second, 50*time.Millisecond)
}

// A second Lock of a held key in the same instance waits for the Unlock.
func (suite *StorageConsulTestSuite) TestLockSameKeyTwice() {
	ctx := context.Background()
	const key = "example.com/twice"

	suite.Require().NoError(suite.sg.Lock(ctx, key))

	acquired := make(chan error, 1)
	go func() { acquired <- suite.sg.Lock(ctx, key) }()

	select {
	case err := <-acquired:
		suite.FailNow("second Lock returned while the key was held", "err: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	suite.Require().NoError(suite.sg.Unlock(ctx, key))
	select {
	case err := <-acquired:
		suite.Require().NoError(err)
	case <-time.After(10 * time.Second):
		suite.FailNow("second Lock did not get the lock after Unlock")
	}
	suite.Require().NoError(suite.sg.Unlock(ctx, key))
	suite.Error(suite.sg.Unlock(ctx, key), "the lock is released already")
}

// A Lock whose context ends while waiting fails, records nothing and leaves
// no consul session behind.
func (suite *StorageConsulTestSuite) TestLockContextCanceled() {
	const key = "example.com/canceled"

	suite.Require().NoError(suite.sg.Lock(context.Background(), key))

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := suite.sg2.Lock(ctx, key)
	suite.Require().Error(err)
	suite.True(errors.Is(err, context.DeadlineExceeded), "err: %v", err)
	// promptly, not after consul's 15s blocking query
	suite.Less(time.Since(start), 2*time.Second)
	suite.Empty(suite.sg2.locks.locks)
	suite.Error(suite.sg2.Unlock(context.Background(), key))

	// already canceled: returns at once
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	start = time.Now()
	suite.ErrorIs(suite.sg2.Lock(canceled, key), context.Canceled)
	suite.Less(time.Since(start), time.Second)

	// only the holder's session is left once the waiting lock attempts,
	// which end with their current blocking query, have cleaned up
	suite.Eventually(func() bool { return suite.sessions() == 1 }, 20*time.Second, 100*time.Millisecond)

	suite.Require().NoError(suite.sg.Unlock(context.Background(), key))
	suite.Eventually(func() bool { return suite.sessions() == 0 }, 5*time.Second, 50*time.Millisecond)
}

func (suite *StorageConsulTestSuite) TestUnlockNotLocked() {
	err := suite.sg.Unlock(context.Background(), "example.com/never-locked")
	suite.Error(err)
}

func TestStorageConsulTestSuite(t *testing.T) {
	suite.Run(t, new(StorageConsulTestSuite))
}
