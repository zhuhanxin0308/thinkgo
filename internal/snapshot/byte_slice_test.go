package snapshot

import (
	"errors"
	"strconv"
	"testing"
)

type byteLeafResource byte

func (*byteLeafResource) Close() error { return nil }

func TestBulkByteSnapshot(t *testing.T) {
	type blob []byte
	original := make(blob, 4, 16)
	original[0] = 7
	budget := 7 // array + two slice visits + four distinct byte nodes
	v, err := CopyAtWithBudget([2]blob{original, original}, 0, nil, &budget)
	if err != nil || budget != 0 {
		t.Fatalf("copy: %v; remaining %d", err, budget)
	}
	c := v.([2]blob)
	if c[0][0] != 7 || cap(c[0]) != len(original) {
		t.Fatal("wrong bytes or capacity")
	}
	c[0][0] = 8
	if c[1][0] != 8 || original[0] != 7 {
		t.Fatal("incorrect aliasing or source mutation")
	}
	if _, err := Copy([2]blob{original[:2], original[1:]}); !errors.Is(err, ErrUnsupportedValue) {
		t.Fatalf("overlap accepted: %v", err)
	}
	for _, d := range []blob{nil, {}} {
		remaining := 1
		r, err := CopyAtWithBudget(d, MaxDepth, nil, &remaining)
		if err != nil || (r.(blob) == nil) != (d == nil) || remaining != 0 {
			t.Fatalf("empty value %v, %v; remaining %d", r, err, remaining)
		}
	}
	for _, v := range []any{[]byteLeafResource{1}, sliceResource{1}} {
		if _, err := Copy(v); !errors.Is(err, ErrUnsupportedValue) {
			t.Fatalf("accepted resource %T: %v", v, err)
		}
	}
}

func TestBulkByteSnapshotDepthAndBudget(t *testing.T) {
	for _, tc := range []struct {
		depth, budget, remaining int
		want                     error
	}{
		{MaxDepth - 1, 3, 0, nil},
		{MaxDepth, 3, 1, ErrUnsupportedValue}, // consumes only first attempted child
		{MaxDepth - 1, 2, 1, ErrNodeLimit},    // preflight before materialization
	} {
		remaining := tc.budget
		v, err := CopyAtWithBudget([]byte{4, 5}, tc.depth, nil, &remaining)
		if !errors.Is(err, tc.want) || remaining != tc.remaining {
			t.Fatalf("depth %d: %v, %v; remaining %d", tc.depth, v, err, remaining)
		}
	}

	// A repeated view takes the visited-reference path; its height must still include the byte leaves.
	data := []byte{42}
	x := struct {
		Shallow []byte
		Deep    *[]byte
	}{data, &data}
	if _, err := CopyAt(x, MaxDepth-2, nil); !errors.Is(err, ErrUnsupportedValue) {
		t.Fatalf("deep alias should fail: %v", err)
	}
}

func BenchmarkCopyByteSlice(b *testing.B) {
	for _, n := range []int{4 << 10, 64 << 10, 1 << 20} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			input := make([]byte, n)
			b.ReportAllocs()
			b.SetBytes(int64(n))
			for b.Loop() {
				if _, err := Copy(input); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
