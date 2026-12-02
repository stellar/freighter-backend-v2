package users

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/auth"
	"github.com/stellar/freighter-backend-v2/internal/db"
)

// newID returns a fresh canonical source id (hex of 32 random bytes). The store
// never verifies signatures, so a random id stands in for a real public key.
func newID(t *testing.T) string {
	t.Helper()
	var b [32]byte
	_, err := rand.Read(b[:])
	require.NoError(t, err)
	return hex.EncodeToString(b[:])
}

func phrase(id string) Source    { return Source{ID: id, Kind: auth.SourceKindPhrase} }
func secretKey(id string) Source { return Source{ID: id, Kind: auth.SourceKindSecretKey} }

// linkDB wraps the pool with the row-level assertions every case needs.
type linkDB struct {
	t    *testing.T
	pool *pgxpool.Pool
}

// ownerOf returns the users.id that source id points at, failing if it has no row.
func (d linkDB) ownerOf(id string) uuid.UUID {
	d.t.Helper()
	var u uuid.UUID
	require.NoError(d.t, d.pool.QueryRow(context.Background(),
		`SELECT user_id FROM user_sources WHERE source_id = $1`, id).Scan(&u), "source %s has no row", id)
	return u
}

// hasRow reports whether source id has a user_sources row.
func (d linkDB) hasRow(id string) bool {
	d.t.Helper()
	var n int
	require.NoError(d.t, d.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_sources WHERE source_id = $1`, id).Scan(&n))
	return n == 1
}

// clusterIDs returns the source ids under user, sorted by creation.
func (d linkDB) clusterIDs(user uuid.UUID) []string {
	d.t.Helper()
	rows, err := d.pool.Query(context.Background(),
		`SELECT source_id FROM user_sources WHERE user_id = $1 ORDER BY created_at, source_id`, user)
	require.NoError(d.t, err)
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(d.t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(d.t, rows.Err())
	return ids
}

// canonicalOf returns users.canonical_source_id for user.
func (d linkDB) canonicalOf(user uuid.UUID) string {
	d.t.Helper()
	var c string
	require.NoError(d.t, d.pool.QueryRow(context.Background(),
		`SELECT canonical_source_id FROM users WHERE id = $1`, user).Scan(&c))
	return c
}

// usersWithCanonical counts users rows whose canonical_source_id is id.
func (d linkDB) usersWithCanonical(id string) int {
	d.t.Helper()
	var n int
	require.NoError(d.t, d.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM users WHERE canonical_source_id = $1`, id).Scan(&n))
	return n
}

// assertNoCrossClusterWrites is the invariant every conflict case must hold:
// each foreign source still points at its original owner, and every row the
// call wrote belongs to the caller's cluster. It deliberately does not assert
// that nothing changed: the conflict branch still writes the caller's unclaimed
// sources.
func (d linkDB) assertNoCrossClusterWrites(res *LinkResult, foreign map[string]uuid.UUID) {
	d.t.Helper()
	for id, owner := range foreign {
		assert.Equal(d.t, owner, d.ownerOf(id), "foreign source %s must still point at its original cluster", id)
		assert.Contains(d.t, res.Conflicts, id)
	}
	for _, s := range res.Sources {
		assert.Equal(d.t, res.UserID, d.ownerOf(s.ID), "returned source %s must belong to the caller's cluster", s.ID)
		assert.NotContains(d.t, res.Conflicts, s.ID, "a source cannot be both linked and in conflict")
	}
}

func idsOf(sources []LinkedSource) []string {
	out := make([]string, len(sources))
	for i, s := range sources {
		out[i] = s.ID
	}
	return out
}

// TestLink_Postgres runs the resolve-by-signer matrix, the canonical-root
// invariants, the concurrency cases, and the rejection cases of the user-link
// endpoint against a migrated Postgres. One container is shared by all
// subtests; every case uses fresh random ids, so cases cannot see each other
// and assertions are scoped to the rows each case touches.
func TestLink_Postgres(t *testing.T) {
	dsn := startMigratedPostgres(t)
	ctx := context.Background()
	pool, err := db.OpenDBConnectionPool(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()

	d := linkDB{t: t, pool: pool}
	linker := NewLinker(pool)

	// seed creates a cluster rooted at root with the given extra sources, through
	// the same code path a client would use, and returns its users.id.
	seed := func(t *testing.T, root Source, extra ...Source) uuid.UUID {
		t.Helper()
		res, err := linker.Link(ctx, root.ID, append([]Source{root}, extra...))
		require.NoError(t, err)
		require.Empty(t, res.Conflicts)
		require.True(t, res.Created, "a seed always roots a new cluster")
		require.Equal(t, 1+len(extra), res.Written)
		return res.UserID
	}

	t.Run("matrix", func(t *testing.T) {
		t.Run("fresh wallet links {K, P} signed as P: P is a new cluster, K conflicts, U1 unchanged", func(t *testing.T) {
			K, P := newID(t), newID(t)
			u1 := seed(t, secretKey(K))

			res, err := linker.Link(ctx, P, []Source{secretKey(K), phrase(P)})
			require.NoError(t, err)
			assert.NotEqual(t, u1, res.UserID)
			assert.Equal(t, P, res.CanonicalSourceID)
			assert.Equal(t, []string{P}, idsOf(res.Sources))
			assert.Equal(t, []string{K}, res.Conflicts)
			assert.True(t, res.Created)
			assert.Equal(t, 1, res.Written, "only P was written; K is a conflict")
			assert.Equal(t, []string{K}, d.clusterIDs(u1), "U1 gained no row")
			d.assertNoCrossClusterWrites(res, map[string]uuid.UUID{K: u1})
		})

		t.Run("fresh wallet links {K} signed as K: resolves to U1; then {K, P2} signed as K attaches P2 to U1", func(t *testing.T) {
			K, P2 := newID(t), newID(t)
			u1 := seed(t, secretKey(K))

			res, err := linker.Link(ctx, K, []Source{secretKey(K)})
			require.NoError(t, err)
			assert.Equal(t, u1, res.UserID)
			assert.Equal(t, K, res.CanonicalSourceID)
			assert.Empty(t, res.Conflicts)
			assert.False(t, res.Created)
			assert.Zero(t, res.Written)
			assert.Equal(t, []string{K}, d.clusterIDs(u1))

			res, err = linker.Link(ctx, K, []Source{secretKey(K), phrase(P2)})
			require.NoError(t, err)
			assert.Equal(t, u1, res.UserID)
			assert.Empty(t, res.Conflicts)
			assert.False(t, res.Created)
			assert.Equal(t, 1, res.Written)
			assert.ElementsMatch(t, []string{K, P2}, idsOf(res.Sources))
			assert.Equal(t, u1, d.ownerOf(P2))
			assert.Equal(t, K, d.canonicalOf(u1), "canonical id is unchanged by a later phrase")
		})

		t.Run("U2 holds phrase A: {A, K2} signed as A attaches K2 to U2", func(t *testing.T) {
			A, K2 := newID(t), newID(t)
			u2 := seed(t, phrase(A))

			res, err := linker.Link(ctx, A, []Source{phrase(A), secretKey(K2)})
			require.NoError(t, err)
			assert.Equal(t, u2, res.UserID)
			assert.Empty(t, res.Conflicts)
			assert.Equal(t, u2, d.ownerOf(K2))
			assert.ElementsMatch(t, []string{A, K2}, d.clusterIDs(u2))
		})

		t.Run("U2 holds phrase A: {A, K2} signed as K2 makes K2 a new cluster, A conflicts, U2 unchanged", func(t *testing.T) {
			A, K2 := newID(t), newID(t)
			u2 := seed(t, phrase(A))

			res, err := linker.Link(ctx, K2, []Source{phrase(A), secretKey(K2)})
			require.NoError(t, err)
			assert.NotEqual(t, u2, res.UserID)
			assert.Equal(t, K2, res.CanonicalSourceID)
			assert.Equal(t, []string{A}, res.Conflicts)
			assert.Equal(t, []string{A}, d.clusterIDs(u2), "U2 unchanged")
			d.assertNoCrossClusterWrites(res, map[string]uuid.UUID{A: u2})
		})

		t.Run("U1 holds A, k1, k2: {k2} signed as k2 resolves to U1", func(t *testing.T) {
			A, k1, k2 := newID(t), newID(t), newID(t)
			u1 := seed(t, phrase(A), secretKey(k1), secretKey(k2))

			res, err := linker.Link(ctx, k2, []Source{secretKey(k2)})
			require.NoError(t, err)
			assert.Equal(t, u1, res.UserID)
			assert.Equal(t, A, res.CanonicalSourceID, "resolves to the cluster's root, not the signer")
			assert.ElementsMatch(t, []string{A, k1, k2}, idsOf(res.Sources))
			assert.Empty(t, res.Conflicts)
		})

		t.Run("U1 holds A, k1, k2: {k2, P} signed as P makes P a new cluster, k2 conflicts, U1 unchanged", func(t *testing.T) {
			A, k1, k2, P := newID(t), newID(t), newID(t), newID(t)
			u1 := seed(t, phrase(A), secretKey(k1), secretKey(k2))

			res, err := linker.Link(ctx, P, []Source{secretKey(k2), phrase(P)})
			require.NoError(t, err)
			assert.NotEqual(t, u1, res.UserID)
			assert.Equal(t, P, res.CanonicalSourceID)
			assert.Equal(t, []string{k2}, res.Conflicts)
			assert.ElementsMatch(t, []string{A, k1, k2}, d.clusterIDs(u1), "U1 gains no row")
			d.assertNoCrossClusterWrites(res, map[string]uuid.UUID{k2: u1})
		})

		t.Run("key first, then phrase: {k2} as k2 owns UK; {A, k1, k2} as A forms a new cluster with k2 in conflicts, UK unchanged", func(t *testing.T) {
			A, k1, k2 := newID(t), newID(t), newID(t)
			uk := seed(t, secretKey(k2))

			res, err := linker.Link(ctx, A, []Source{phrase(A), secretKey(k1), secretKey(k2)})
			require.NoError(t, err)
			assert.NotEqual(t, uk, res.UserID)
			assert.Equal(t, A, res.CanonicalSourceID, "A is canonical")
			assert.ElementsMatch(t, []string{A, k1}, idsOf(res.Sources))
			assert.Equal(t, []string{k2}, res.Conflicts)
			assert.Equal(t, []string{k2}, d.clusterIDs(uk), "UK unchanged")
			assert.Equal(t, k2, d.canonicalOf(uk))
			d.assertNoCrossClusterWrites(res, map[string]uuid.UUID{k2: uk})
		})

		t.Run("foreign sources from two different users both come back in conflicts", func(t *testing.T) {
			A, B, P, K := newID(t), newID(t), newID(t), newID(t)
			ua := seed(t, phrase(A))
			ub := seed(t, phrase(B))

			res, err := linker.Link(ctx, P, []Source{phrase(P), phrase(A), phrase(B), secretKey(K)})
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{A, B}, res.Conflicts)
			assert.ElementsMatch(t, []string{P, K}, idsOf(res.Sources), "the caller's unclaimed sources are still written")
			assert.Equal(t, []string{A}, d.clusterIDs(ua))
			assert.Equal(t, []string{B}, d.clusterIDs(ub))
			d.assertNoCrossClusterWrites(res, map[string]uuid.UUID{A: ua, B: ub})
		})
	})

	t.Run("canonical id is the root", func(t *testing.T) {
		P, k1, k2, k3 := newID(t), newID(t), newID(t), newID(t)
		u := seed(t, phrase(P), secretKey(k1), secretKey(k2), secretKey(k3))
		assert.Equal(t, P, d.canonicalOf(u))

		// An empty wallet signing in as k2 changes nothing.
		res, err := linker.Link(ctx, k2, []Source{secretKey(k2)})
		require.NoError(t, err)
		assert.Equal(t, u, res.UserID)
		assert.Equal(t, P, d.canonicalOf(u))

		// A secret-key-only cluster that gains a phrase later keeps its key as root.
		k := newID(t)
		uk := seed(t, secretKey(k))
		late := newID(t)
		res, err = linker.Link(ctx, k, []Source{secretKey(k), phrase(late)})
		require.NoError(t, err)
		assert.Equal(t, uk, res.UserID)
		assert.Equal(t, k, res.CanonicalSourceID)
		assert.Equal(t, k, d.canonicalOf(uk), "attaching a phrase later never re-roots the cluster")

		var nulls int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE canonical_source_id IS NULL`).Scan(&nulls))
		assert.Zero(t, nulls)
	})

	t.Run("concurrency", func(t *testing.T) {
		t.Run("same signer: two callers sign as the same unclaimed source, exactly one users row", func(t *testing.T) {
			for i := 0; i < 100; i++ {
				S := newID(t)
				results := make([]*LinkResult, 2)
				errs := make([]error, 2)
				var wg sync.WaitGroup
				for c := 0; c < 2; c++ {
					wg.Add(1)
					go func(c int) {
						defer wg.Done()
						results[c], errs[c] = linker.Link(ctx, S, []Source{phrase(S)})
					}(c)
				}
				wg.Wait()
				for c := 0; c < 2; c++ {
					require.NoError(t, errs[c], "iteration %d caller %d", i, c)
				}
				assert.Equal(t, results[0].UserID, results[1].UserID, "iteration %d: both callers resolve to the same user", i)
				assert.Equal(t, 1, d.usersWithCanonical(S), "iteration %d: exactly one users row", i)
				assert.Equal(t, results[0].UserID, d.ownerOf(S))
			}
		})

		t.Run("different signers: P and Q both include new key K; two users rows, K under the first, conflict for the second", func(t *testing.T) {
			for i := 0; i < 20; i++ {
				P, Q, K := newID(t), newID(t), newID(t)
				results := make([]*LinkResult, 2)
				errs := make([]error, 2)
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					results[0], errs[0] = linker.Link(ctx, P, []Source{phrase(P), secretKey(K)})
				}()
				go func() {
					defer wg.Done()
					results[1], errs[1] = linker.Link(ctx, Q, []Source{phrase(Q), secretKey(K)})
				}()
				wg.Wait()
				require.NoError(t, errs[0])
				require.NoError(t, errs[1])
				assert.NotEqual(t, results[0].UserID, results[1].UserID)
				assert.Equal(t, 1, d.usersWithCanonical(P))
				assert.Equal(t, 1, d.usersWithCanonical(Q))

				// Whichever caller took the locks first owns K; the other sees it in conflicts.
				owner := d.ownerOf(K)
				var winner, loser *LinkResult
				if owner == results[0].UserID {
					winner, loser = results[0], results[1]
				} else {
					require.Equal(t, results[1].UserID, owner, "K must belong to one of the two callers")
					winner, loser = results[1], results[0]
				}
				assert.Empty(t, winner.Conflicts, "iteration %d", i)
				assert.Contains(t, idsOf(winner.Sources), K)
				assert.Equal(t, []string{K}, loser.Conflicts, "iteration %d", i)
				assert.NotContains(t, idsOf(loser.Sources), K)
			}
		})
	})

	t.Run("signer lock held past lock_timeout: ErrTimeout, nothing written, and the link succeeds once released", func(t *testing.T) {
		S := newID(t)

		// Hold S's signer lock from a raw transaction, exactly as a slow
		// concurrent link signed as S would.
		holder, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer holder.Rollback(ctx) //nolint:errcheck // released below; no-op after
		_, err = holder.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, S)
		require.NoError(t, err)

		start := time.Now()
		res, err := linker.Link(ctx, S, []Source{phrase(S)})
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Nil(t, res)
		assert.ErrorIs(t, err, ErrTimeout)
		assert.NotErrorIs(t, err, context.DeadlineExceeded, "the store's own timeout, not the context's")
		assert.GreaterOrEqual(t, elapsed, time.Duration(linkLockTimeoutMs)*time.Millisecond, "waited the full lock_timeout")
		assert.Less(t, elapsed, time.Duration(linkStatementTimeoutMs)*time.Millisecond, "gave up before statement_timeout")
		assert.False(t, d.hasRow(S), "the failed link wrote nothing")
		assert.Equal(t, 0, d.usersWithCanonical(S))

		require.NoError(t, holder.Rollback(ctx))
		res, err = linker.Link(ctx, S, []Source{phrase(S)})
		require.NoError(t, err)
		assert.True(t, res.Created)
		assert.Equal(t, res.UserID, d.ownerOf(S))
	})

	t.Run("pool exhausted: the caller's deadline bounds the wait for a connection, nothing written", func(t *testing.T) {
		// A one-connection pool whose only connection is held elsewhere, as a
		// saturated production pool looks to the next request. Nothing in the
		// store bounds this wait; the caller's context deadline must.
		cfg := db.DefaultPoolConfig()
		cfg.MaxConns, cfg.MinConns = 1, 0
		small, err := db.OpenDBConnectionPool(ctx, dsn, cfg)
		require.NoError(t, err)
		defer small.Close()
		held, err := small.Acquire(ctx)
		require.NoError(t, err)
		defer held.Release()

		S := newID(t)
		const budget = 500 * time.Millisecond
		deadlineCtx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		start := time.Now()
		res, err := NewLinker(small).Link(deadlineCtx, S, []Source{phrase(S)})
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Nil(t, res)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.GreaterOrEqual(t, elapsed, budget, "waited for the budget, not less")
		assert.Less(t, elapsed, 4*budget, "gave up at the budget, not at a store timeout")
		assert.False(t, d.hasRow(S), "nothing was written")
		assert.Equal(t, 0, d.usersWithCanonical(S))

		held.Release()
		res, err = NewLinker(small).Link(ctx, S, []Source{phrase(S)})
		require.NoError(t, err)
		assert.True(t, res.Created)
		assert.Equal(t, res.UserID, d.ownerOf(S))
	})

	t.Run("concurrency without per-source locks", func(t *testing.T) {
		t.Run("new signer S races a caller P that links S as a source: S joins P or P conflicts, never both, never an orphan users row", func(t *testing.T) {
			joined, rooted := 0, 0 // logged so a run shows both branches were exercised
			defer func() { t.Logf("S joined P's cluster %d times, rooted its own %d times", joined, rooted) }()
			for i := 0; i < 100; i++ {
				P, S := newID(t), newID(t)
				var (
					resP, resS *LinkResult
					errP, errS error
					wg         sync.WaitGroup
				)
				wg.Add(2)
				go func() {
					defer wg.Done()
					resP, errP = linker.Link(ctx, P, []Source{phrase(P), secretKey(S)})
				}()
				go func() {
					defer wg.Done()
					resS, errS = linker.Link(ctx, S, []Source{secretKey(S)})
				}()
				wg.Wait()
				require.NoError(t, errP, "iteration %d", i)
				require.NoError(t, errS, "iteration %d", i)

				owner := d.ownerOf(S)
				if owner == resP.UserID {
					joined++
					// P got there first: S consented to P's link, so S is a member of
					// P's cluster and S's own call resolves to it, with no users row
					// of S's own left behind.
					assert.Equal(t, resP.UserID, resS.UserID, "iteration %d: S resolves to P's cluster", i)
					assert.Equal(t, P, resS.CanonicalSourceID, "iteration %d", i)
					assert.Empty(t, resP.Conflicts, "iteration %d", i)
					assert.False(t, resS.Created, "iteration %d: the provisional users row was rolled back", i)
					assert.Zero(t, resS.Written, "iteration %d", i)
					assert.Zero(t, d.usersWithCanonical(S), "iteration %d: no orphan users row for S", i)
				} else {
					rooted++
					// S got there first: it roots its own cluster and P sees a conflict.
					require.Equal(t, resS.UserID, owner, "iteration %d: S must be under one of the two callers", i)
					assert.Equal(t, S, resS.CanonicalSourceID, "iteration %d", i)
					assert.True(t, resS.Created, "iteration %d", i)
					assert.Equal(t, []string{S}, resP.Conflicts, "iteration %d", i)
					assert.Equal(t, 1, d.usersWithCanonical(S), "iteration %d", i)
				}
				assert.Equal(t, 1, d.usersWithCanonical(P), "iteration %d", i)
			}
		})

		t.Run("two callers with overlapping batches in opposite order do not deadlock", func(t *testing.T) {
			for i := 0; i < 50; i++ {
				P, Q := newID(t), newID(t)
				shared := []Source{secretKey(newID(t)), secretKey(newID(t)), secretKey(newID(t)), secretKey(newID(t))}
				reversed := make([]Source, len(shared))
				for j, s := range shared {
					reversed[len(shared)-1-j] = s
				}
				var (
					resP, resQ *LinkResult
					errP, errQ error
					wg         sync.WaitGroup
				)
				wg.Add(2)
				go func() {
					defer wg.Done()
					resP, errP = linker.Link(ctx, P, append([]Source{phrase(P)}, shared...))
				}()
				go func() {
					defer wg.Done()
					resQ, errQ = linker.Link(ctx, Q, append([]Source{phrase(Q)}, reversed...))
				}()
				wg.Wait()
				require.NoError(t, errP, "iteration %d", i)
				require.NoError(t, errQ, "iteration %d", i)
				// Every shared key ended up under exactly one of them and the other
				// reports it; the split need not be all-or-nothing.
				for _, s := range shared {
					owner := d.ownerOf(s.ID)
					switch owner {
					case resP.UserID:
						assert.Contains(t, resQ.Conflicts, s.ID, "iteration %d", i)
					case resQ.UserID:
						assert.Contains(t, resP.Conflicts, s.ID, "iteration %d", i)
					default:
						t.Fatalf("iteration %d: %s belongs to neither caller", i, s.ID)
					}
				}
			}
		})
	})

	t.Run("a users row left without its source row by a manual edit fails the link and writes nothing", func(t *testing.T) {
		S, K := newID(t), newID(t)
		_, err := pool.Exec(ctx, `INSERT INTO users (canonical_source_id) VALUES ($1)`, S)
		require.NoError(t, err)

		res, err := linker.Link(ctx, S, []Source{phrase(S), secretKey(K)})
		require.Error(t, err)
		assert.Nil(t, res)
		assert.Contains(t, err.Error(), "exists without its source row", "the error names the inconsistency to repair")
		assert.False(t, d.hasRow(S))
		assert.False(t, d.hasRow(K))
		assert.Equal(t, 1, d.usersWithCanonical(S))
	})

	t.Run("full batch of MaxLinkSources sources links in one call", func(t *testing.T) {
		P := newID(t)
		sources := []Source{phrase(P)}
		for len(sources) < MaxLinkSources {
			sources = append(sources, secretKey(newID(t)))
		}
		res, err := linker.Link(ctx, P, sources)
		require.NoError(t, err)
		assert.Len(t, res.Sources, MaxLinkSources)
		assert.Empty(t, res.Conflicts)
		assert.Equal(t, fmt.Sprint(MaxLinkSources), fmt.Sprint(len(d.clusterIDs(res.UserID))))
	})

	t.Run("source cap", func(t *testing.T) {
		// fill builds a cluster of exactly n sources through Link, in batches of
		// at most MaxLinkSources signed by the root, and returns the root id, the
		// users.id and every member id (root first).
		fill := func(t *testing.T, n int) (string, uuid.UUID, []string) {
			t.Helper()
			root := newID(t)
			members := []string{root}
			var user uuid.UUID
			for first := true; first || len(members) < n; first = false {
				batch := []Source{phrase(root)}
				for len(batch) < MaxLinkSources && len(members) < n {
					id := newID(t)
					batch = append(batch, secretKey(id))
					members = append(members, id)
				}
				res, err := linker.Link(ctx, root, batch)
				require.NoError(t, err)
				user = res.UserID
			}
			require.Len(t, d.clusterIDs(user), n)
			return root, user, members
		}

		t.Run("a cluster fills to exactly MaxSourcesPerUser, then one more source is rejected and not written", func(t *testing.T) {
			root, user, _ := fill(t, MaxSourcesPerUser)

			extra := newID(t)
			res, err := linker.Link(ctx, root, []Source{phrase(root), secretKey(extra)})
			require.ErrorIs(t, err, ErrClusterFull)
			assert.Nil(t, res)
			assert.False(t, d.hasRow(extra))
			assert.Len(t, d.clusterIDs(user), MaxSourcesPerUser)
		})

		t.Run("a batch that straddles the cap is rejected whole, and the part that fits links on its own", func(t *testing.T) {
			root, user, members := fill(t, MaxSourcesPerUser-1)

			fits, over := newID(t), newID(t)
			_, err := linker.Link(ctx, root, []Source{phrase(root), secretKey(members[1]), secretKey(fits), secretKey(over)})
			require.ErrorIs(t, err, ErrClusterFull)
			assert.False(t, d.hasRow(fits), "nothing from a rejected batch is written")
			assert.False(t, d.hasRow(over))
			assert.Len(t, d.clusterIDs(user), MaxSourcesPerUser-1)

			res, err := linker.Link(ctx, root, []Source{phrase(root), secretKey(fits)})
			require.NoError(t, err)
			assert.Equal(t, 1, res.Written)
			assert.Len(t, res.Sources, MaxSourcesPerUser)
		})

		t.Run("a user at the cap can still re-link sources it already holds", func(t *testing.T) {
			root, user, members := fill(t, MaxSourcesPerUser)

			batch := []Source{phrase(root)}
			for _, id := range members[1:MaxLinkSources] {
				batch = append(batch, secretKey(id))
			}
			res, err := linker.Link(ctx, root, batch)
			require.NoError(t, err)
			assert.Equal(t, user, res.UserID)
			assert.Zero(t, res.Written)
			assert.Len(t, res.Sources, MaxSourcesPerUser)

			// Signed by a non-root member, too.
			res, err = linker.Link(ctx, members[1], []Source{secretKey(members[1])})
			require.NoError(t, err)
			assert.Equal(t, user, res.UserID)
			assert.Len(t, res.Sources, MaxSourcesPerUser)
		})

		t.Run("a foreign source at the cap is a conflict, not a cap rejection", func(t *testing.T) {
			root, user, _ := fill(t, MaxSourcesPerUser)
			F := newID(t)
			seed(t, secretKey(F))

			res, err := linker.Link(ctx, root, []Source{phrase(root), secretKey(F)})
			require.NoError(t, err)
			assert.Equal(t, []string{F}, res.Conflicts)
			assert.Len(t, d.clusterIDs(user), MaxSourcesPerUser)
		})

		t.Run("a link waits for another member's in-flight link and then counts its rows: the last slot goes to one of them", func(t *testing.T) {
			root, user, _ := fill(t, MaxSourcesPerUser-1)

			// Stand in for another member's link that is mid-transaction: it holds
			// the users row lock and has written the row that fills the cluster,
			// but has not committed. Without the row lock the link below would not
			// see that row, would count MaxSourcesPerUser and commit, and the
			// cluster would end one over the cap.
			theirs := newID(t)
			holder, err := pool.Begin(ctx)
			require.NoError(t, err)
			defer holder.Rollback(ctx) //nolint:errcheck // committed below; no-op after
			_, err = holder.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE`, user)
			require.NoError(t, err)
			_, err = holder.Exec(ctx, `INSERT INTO user_sources (source_id, user_id, kind) VALUES ($1, $2, $3)`,
				theirs, user, auth.SourceKindSecretKey)
			require.NoError(t, err)

			ours := newID(t)
			done := make(chan error, 1)
			go func() {
				_, linkErr := linker.Link(ctx, root, []Source{phrase(root), secretKey(ours)})
				done <- linkErr
			}()

			select {
			case linkErr := <-done:
				t.Fatalf("link returned while the users row was locked (err: %v)", linkErr)
			case <-time.After(500 * time.Millisecond):
			}

			require.NoError(t, holder.Commit(ctx))
			require.ErrorIs(t, <-done, ErrClusterFull)
			assert.True(t, d.hasRow(theirs))
			assert.False(t, d.hasRow(ours))
			assert.Len(t, d.clusterIDs(user), MaxSourcesPerUser)
		})
	})
}
