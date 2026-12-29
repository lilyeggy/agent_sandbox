// Package proptest provides a tiny deterministic property-test harness.
package proptest

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"testing"
)

// Seed returns the seed used for property runs. Override with PROP_SEED to
// explore different counterexamples; failures print the seed and iteration.
func Seed() int64 {
	if s := os.Getenv("PROP_SEED"); s != "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	}
	return 1
}

// Check runs prop over iterations generated inputs and reports the first
// counterexample with its seed and iteration.
func Check[T any](t *testing.T, name string, iterations int, gen func(*rand.Rand) T, prop func(T) error) {
	t.Helper()
	seed := Seed()
	r := rand.New(rand.NewSource(seed))
	for i := 0; i < iterations; i++ {
		in := gen(r)
		if err := prop(in); err != nil {
			t.Fatalf("%s: counterexample at iteration %d (seed=%d): input=%#v: %v", name, i, seed, in, err)
		}
	}
}

// Errorf is a small helper for property bodies.
func Errorf(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}
