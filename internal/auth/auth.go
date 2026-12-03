// Package auth holds the secrets logic: UI password hashing (argon2id),
// random tokens, API key hashing and a short-lived cache of API keys.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"proxyllm/internal/store"
)

// MinPasswordLen is the shortest UI password accepted.
const MinPasswordLen = 12

// argon2id parameters (OWASP: m=19 MiB, t=2, p=1) — modest memory per login.
const (
	argonTime    = 2
	argonMemory  = 19 * 1024
	argonThreads = 1
	argonKeyLen  = 32
)

// ErrWeakPassword is returned for passwords shorter than MinPasswordLen.
var ErrWeakPassword = fmt.Errorf("password must be at least %d characters", MinPasswordLen)

// DefaultAdmin is the login and password of the first UI user when none is
// configured; the UI demands a new password at the first login.
const DefaultAdmin = "admin"

// HashPassword returns an encoded argon2id hash of password, refusing
// passwords shorter than MinPasswordLen.
func HashPassword(password string) (string, error) {
	if len([]rune(password)) < MinPasswordLen {
		return "", ErrWeakPassword
	}
	return hashPassword(password)
}

// HashDefaultPassword hashes the default admin password, which is short on
// purpose and only ever stored together with the must-change mark.
func HashDefaultPassword() (string, error) { return hashPassword(DefaultAdmin) }

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

// CheckPassword reports whether password matches an encoded argon2id hash.
func CheckPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// RandomToken returns n random bytes, URL-safe base64 encoded.
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the OS random source never fails on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// NewAPIKey returns a fresh API key value.
func NewAPIKey() string { return "pk-" + RandomToken(32) }

// Hash returns the hex SHA-256 of a high-entropy secret (API key, session token).
func Hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// Hint returns the visible beginning of a key, for recognising it in the UI.
func Hint(key string) string {
	if len(key) <= 10 {
		return "…"
	}
	return key[:7] + "…"
}

// ErrBadKey means the key is missing, unknown or disabled.
var ErrBadKey = errors.New("invalid API key")

// Keys resolves API keys through a small cache, so a request does not hit
// SQLite every time, and records last use at most once a minute per key.
type Keys struct {
	store *store.Store
	ttl   time.Duration

	mu      sync.Mutex
	cache   map[string]cachedKey
	touched map[int64]time.Time
}

type cachedKey struct {
	key     store.APIKey
	ok      bool
	expires time.Time
}

// NewKeys returns a key resolver over st.
func NewKeys(st *store.Store) *Keys {
	return &Keys{store: st, ttl: 30 * time.Second, cache: map[string]cachedKey{}, touched: map[int64]time.Time{}}
}

// Invalidate drops the cache; call it after any key or permission change.
func (k *Keys) Invalidate() {
	k.mu.Lock()
	k.cache = map[string]cachedKey{}
	k.mu.Unlock()
}

// Resolve returns the enabled API key whose value is secret.
func (k *Keys) Resolve(ctx context.Context, secret string) (store.APIKey, error) {
	if secret == "" {
		return store.APIKey{}, ErrBadKey
	}
	h := Hash(secret)
	now := time.Now()
	k.mu.Lock()
	c, hit := k.cache[h]
	k.mu.Unlock()
	if !hit || now.After(c.expires) {
		key, err := k.store.APIKeyByHash(ctx, h)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return store.APIKey{}, err
		}
		c = cachedKey{key: key, ok: err == nil && key.Enabled, expires: now.Add(k.ttl)}
		k.mu.Lock()
		k.cache[h] = c
		k.mu.Unlock()
	}
	if !c.ok {
		return store.APIKey{}, ErrBadKey
	}
	k.touch(c.key.ID, now)
	return c.key, nil
}

func (k *Keys) touch(id int64, now time.Time) {
	k.mu.Lock()
	last := k.touched[id]
	due := now.Sub(last) >= time.Minute
	if due {
		k.touched[id] = now
	}
	k.mu.Unlock()
	if due {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = k.store.TouchAPIKey(ctx, id, now)
		}()
	}
}

// BearerToken extracts the token from an "Authorization: Bearer …" value.
func BearerToken(header string) string {
	const prefix = "bearer "
	if len(header) > len(prefix) && strings.EqualFold(header[:len(prefix)], prefix) {
		return strings.TrimSpace(header[len(prefix):])
	}
	return ""
}

type ctxKey struct{}

// WithKey returns a context carrying the authenticated API key.
func WithKey(ctx context.Context, k store.APIKey) context.Context {
	return context.WithValue(ctx, ctxKey{}, k)
}

// KeyFrom returns the API key put in the context by WithKey.
func KeyFrom(ctx context.Context) (store.APIKey, bool) {
	k, ok := ctx.Value(ctxKey{}).(store.APIKey)
	return k, ok
}
