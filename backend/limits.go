package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// maxWritesPerDay is how many POST and DELETE requests a merchant may make in a UTC day.
const maxWritesPerDay = 1000

const (
	// The hosted database holds 5 GB. From maxDatabaseBytes on, every POST is refused, but the webhooks
	// still to be sent keep adding to it, with a row for every attempt. From webhookPauseBytes on, those
	// wait too. A database that is really full would also fail DELETEs, and perhaps reads.
	maxDatabaseBytes     = 4 << 30
	webhookPauseBytes    = 9 << 29 // 4.5 GB
	databaseSizeInterval = time.Minute
	databaseSizeTimeout  = 5 * time.Second
)

// limits is how much one client may ask for. It is kept in memory, which is enough for a single
// server: a restart only gives everyone a fresh start. A nil *limits allows everything.
type limits struct {
	// clientIPHeader is the header in which our proxy puts the client's address, or "" without a proxy.
	clientIPHeader string

	requestsPerIP       *keyedLimiter
	signUpsPerIP        *keyedLimiter
	requestsPerMerchant *keyedLimiter
	writesPerMerchant   *dailyCounter
}

func newLimits(clientIPHeader string) *limits {
	return &limits{
		clientIPHeader:      clientIPHeader,
		requestsPerIP:       newKeyedLimiter(20, 40),
		signUpsPerIP:        newKeyedLimiter(rate.Every(time.Hour/5), 5),
		requestsPerMerchant: newKeyedLimiter(10, 20),
		writesPerMerchant:   newDailyCounter(),
	}
}

// limitRequests wraps every route, so that a new one can't forget these limits. /healthz has
// none, because the hosting platform calls it often.
//
// Errors, in the order they are checked:
//   - 503: a POST while the database is full
//   - 429: too many requests from the client's address; Retry-After says when to come back
//
// Some routes have more limits: see limitSignUps and requireMerchant.
func (s *Server) limitRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		// Only POST adds to the database on request. Reading and switching URLs off go on.
		if r.Method == http.MethodPost && s.databaseFull.Load() {
			sendError(w, http.StatusServiceUnavailable, "the database is full: nothing can be added until it is wiped")
			return
		}
		if err := s.limits.checkIP(r); err != nil {
			sendFailure(w, "limit requests", err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// limitSignUps wraps the sign-up, which has no merchant to count by. An attempt with a bad body
// counts too. Too many from the client's address get a 429 with Retry-After.
func (s *Server) limitSignUps(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.limits.checkSignUp(r); err != nil {
			sendFailure(w, "limit sign-ups", err)
			return
		}
		next(w, r)
	}
}

// checkIP counts a request from the client's address. Its error is a *clientError.
func (l *limits) checkIP(r *http.Request) error {
	if l == nil {
		return nil
	}
	return checkRate(l.requestsPerIP, l.clientIP(r), "too many requests from your address")
}

// checkSignUp counts a sign-up from the client's address. Its error is a *clientError.
func (l *limits) checkSignUp(r *http.Request) error {
	if l == nil {
		return nil
	}
	return checkRate(l.signUpsPerIP, l.clientIP(r), "too many sign-ups from your address")
}

// checkMerchant counts a request made with a merchant's key. Every POST and DELETE also counts
// towards the day, even one that then fails or only replays an earlier answer: that is simple, and
// those take work too. A request refused for speed doesn't. Its error is a *clientError.
func (l *limits) checkMerchant(merchantID int64, method string) error {
	if l == nil {
		return nil
	}
	err := checkRate(l.requestsPerMerchant, strconv.FormatInt(merchantID, 10), "too many requests from this merchant")
	if err != nil {
		return err
	}
	if method != http.MethodPost && method != http.MethodDelete {
		return nil
	}
	if ok, retryAfter := l.writesPerMerchant.allow(merchantID, time.Now()); !ok {
		return tooManyRequests(fmt.Sprintf("at most %d POST and DELETE requests a day", maxWritesPerDay), retryAfter)
	}
	return nil
}

// checkRate counts a request under key, and refuses it with msg if there were too many. Its error is
// a *clientError.
func checkRate(limiter *keyedLimiter, key, msg string) error {
	if ok, retryAfter := limiter.allow(key, time.Now()); !ok {
		return tooManyRequests(msg, retryAfter)
	}
	return nil
}

// tooManyRequests returns the *clientError of a 429.
func tooManyRequests(msg string, retryAfter time.Duration) error {
	return &clientError{status: http.StatusTooManyRequests, msg: msg, retryAfter: retryAfter}
}

// clientIP returns the address that a request is counted under. It comes from clientIPHeader if
// that is set and holds an address, and otherwise from the connection: without a proxy that fills
// it in, anyone could send the header and be someone new each time.
func (l *limits) clientIP(r *http.Request) string {
	if l.clientIPHeader != "" {
		if addr, err := netip.ParseAddr(r.Header.Get(l.clientIPHeader)); err == nil {
			return networkOf(addr)
		}
	}
	addrPort, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return networkOf(addrPort.Addr())
}

// networkOf returns an IPv4 address as it is, and the /64 network of an IPv6 address: one
// customer usually gets a whole /64 and could use a new address for every request.
func networkOf(addr netip.Addr) string {
	addr = addr.Unmap() // ::ffff:203.0.113.9 is an IPv4 address too
	if addr.Is4() {
		return addr.String()
	}
	network := netip.PrefixFrom(addr, 64).Masked()
	return network.Addr().String()
}

// unusedKeyAge is when keyedLimiter drops a key. Every limit has fully recovered by then (sign-ups
// take exactly this long), so a dropped key is allowed no more than a kept one.
const unusedKeyAge = time.Hour

// keyedLimiter is a rate limit for each key apart, such as each IP address. It is safe for
// simultaneous use.
type keyedLimiter struct {
	rate  rate.Limit // how many per second come back
	burst int        // how many may pass at once after a quiet time

	mu        sync.Mutex // guards what is below
	keys      map[string]*keyUse
	lastSweep time.Time
}

// keyUse is what a keyedLimiter remembers about one key.
type keyUse struct {
	limiter  *rate.Limiter
	lastUsed time.Time
}

func newKeyedLimiter(perSecond rate.Limit, burst int) *keyedLimiter {
	return &keyedLimiter{rate: perSecond, burst: burst, keys: map[string]*keyUse{}}
}

// allow reports whether key may go ahead now, and if not, how long it has to wait. A refused call
// doesn't make that wait longer.
func (k *keyedLimiter) allow(key string, now time.Time) (ok bool, retryAfter time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.dropUnused(now)

	use, found := k.keys[key]
	if !found {
		use = &keyUse{limiter: rate.NewLimiter(k.rate, k.burst)}
		k.keys[key] = use
	}
	use.lastUsed = now

	// Allow would not say how long to wait. Reserve does, but it also takes a place in the future.
	reservation := use.limiter.ReserveN(now, 1)
	if wait := reservation.DelayFrom(now); wait > 0 {
		reservation.CancelAt(now)
		return false, wait
	}
	return true, 0
}

// dropUnused forgets the keys that were not used for unusedKeyAge. It looks at every key, so it does
// that only once per unusedKeyAge. The caller holds the lock.
func (k *keyedLimiter) dropUnused(now time.Time) {
	if now.Sub(k.lastSweep) < unusedKeyAge {
		return
	}
	k.lastSweep = now
	for key, use := range k.keys {
		if now.Sub(use.lastUsed) >= unusedKeyAge {
			delete(k.keys, key)
		}
	}
}

// dailyCounter counts each merchant's writes of one UTC day. It is safe for simultaneous use.
type dailyCounter struct {
	mu     sync.Mutex // guards what is below
	day    time.Time  // the midnight that the day began with
	writes map[int64]int
}

func newDailyCounter() *dailyCounter {
	return &dailyCounter{writes: map[int64]int{}}
}

// allow counts a write and reports whether the merchant may still make it today. If not, it also
// returns how long it is until midnight UTC.
func (c *dailyCounter) allow(merchantID int64, now time.Time) (ok bool, retryAfter time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// After, because a request that read the clock just before midnight can get here last.
	if today := now.Truncate(24 * time.Hour); today.After(c.day) {
		c.day = today
		clear(c.writes)
	}
	if c.writes[merchantID] >= maxWritesPerDay {
		return false, c.day.Add(24 * time.Hour).Sub(now)
	}
	c.writes[merchantID]++
	return true, 0
}

// checkDatabaseSize sets s.databaseFull if the database holds fullAt bytes or more, and
// s.webhooksPaused if it holds pauseAt or more, and clears them otherwise. If the size can't be read
// within databaseSizeTimeout, the last answers stay.
func checkDatabaseSize(ctx context.Context, s *Server, fullAt, pauseAt int64) {
	// runEvery waits for this to return, so a query that hangs would end the checks for good.
	ctx, cancel := context.WithTimeout(ctx, databaseSizeTimeout)
	defer cancel()
	size, err := s.queries.GetDatabaseSize(ctx)
	if err != nil {
		log.Printf("database size not checked: %v", err)
		return
	}

	setFromSize(&s.databaseFull, size, fullAt, "DATABASE FULL, refusing every POST", "database no longer full")
	setFromSize(&s.webhooksPaused, size, pauseAt, "WEBHOOKS PAUSED", "webhooks go on")
}

// setFromSize sets flag if size is at least limit and clears it otherwise. If that changes it, it logs
// reached or below.
func setFromSize(flag *atomic.Bool, size, limit int64, reached, below string) {
	isReached := size >= limit
	if wasReached := flag.Swap(isReached); wasReached == isReached {
		return
	}
	msg := below
	if isReached {
		msg = reached
	}
	log.Printf("%s: %d bytes, limit %d", msg, size, limit)
}
