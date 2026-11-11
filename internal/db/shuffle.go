package db

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"hash/fnv"

	sqlite "modernc.org/sqlite"
)

// ShuffleFunc is the SQL name of the seeded shuffle ordering function.
// search.OrderBy renders it into an ORDER BY clause; nothing else should
// need the literal.
const ShuffleFunc = "mm_shuffle"

// init registers mm_shuffle(id, seed) with the SQLite driver.
//
// Registration is global and applies to every connection opened
// afterwards — including the throwaway stores in internal/mtest — so it
// belongs here rather than in Open, which would try to register the same
// name once per database and fail on the second.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction(ShuffleFunc, 2, shuffle)
}

// ShuffleKey is the ordering key for one record under one seed: a
// deterministic 64-bit hash of the seed and the id. Sorting by it yields
// a shuffled order that is a *pure function* of (seed, id) — which is
// the whole point.
//
// Random playback needs an order that survives pagination: page two must
// continue page one rather than reshuffle, and reopening a session from
// its URL must resume the same order. ORDER BY random() gives neither
// (SQLite re-rolls it per row, per query), and the alternatives all
// require materializing the order somewhere — in the browser, in a
// table, or in a per-process registry — for a result set that can be
// 14k files. Hashing instead means nothing is stored anywhere: a session
// is (query, seed, index), and any of the three can be recomputed from
// the other two. See TC-0014.
//
// The exported Go form exists so the same order can be applied to a set
// that is already in memory (collection membership, which the API
// returns whole) without a round trip through SQL.
func ShuffleKey(id string, seed int64) int64 {
	h := fnv.New64a()
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(seed))
	h.Write(b[:])
	h.Write([]byte(id))
	return int64(h.Sum64())
}

// shuffle is the SQL binding for ShuffleKey. The driver hands TEXT
// arguments over as string and INTEGER as int64.
func shuffle(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("%s: want 2 arguments, got %d", ShuffleFunc, len(args))
	}
	var id string
	switch v := args[0].(type) {
	case string:
		id = v
	case []byte:
		id = string(v)
	case nil:
		// A NULL id cannot happen (files.id is the primary key), but
		// ordering must not error if it somehow does.
		id = ""
	default:
		return nil, fmt.Errorf("%s: first argument must be text, got %T", ShuffleFunc, args[0])
	}
	seed, ok := args[1].(int64)
	if !ok {
		return nil, fmt.Errorf("%s: second argument must be an integer, got %T", ShuffleFunc, args[1])
	}
	return ShuffleKey(id, seed), nil
}
