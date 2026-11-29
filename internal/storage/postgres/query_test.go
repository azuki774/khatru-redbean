package postgres

import (
	"math"
	"strings"
	"testing"

	"github.com/azuki774/khatru-redbean/internal/nostr"
)

func testBackend() *PostgresBackend {
	return &PostgresBackend{
		QueryLimit:        queryLimit,
		QueryIDsLimit:     queryIDsLimit,
		QueryAuthorsLimit: queryAuthorsLimit,
		QueryKindsLimit:   queryKindsLimit,
		QueryTagsLimit:    queryTagsLimit,
	}
}

// NIP-01 filters may carry any int64 in since/until, but the created_at and
// kind columns are int4: an out-of-range bind value used to fail the whole
// query. The builder clamps since/until (ordering comparisons) and drops
// out-of-range kinds from the IN list (equality matches must not shift).
func TestQueryEventsSqlClampsTimestampsToInt4(t *testing.T) {
	maxInt32 := int64(math.MaxInt32)
	minInt32 := int64(math.MinInt32)
	now := int64(1764000000)

	tests := []struct {
		name      string
		filter    nostr.Filter
		wantSince any
		wantUntil any
		wantKinds []any
		wantFalse bool // all kinds dropped: query must match nothing
	}{
		{
			name:      "since at int64 max is clamped to int4 max",
			filter:    nostr.Filter{Kinds: []int{1}, Since: (*nostr.Timestamp)(&[]int64{math.MaxInt64}[0])},
			wantKinds: []any{int32(1)},
			wantSince: int32(maxInt32),
		},
		{
			name:      "since at int64 min is clamped to int4 min",
			filter:    nostr.Filter{Kinds: []int{1}, Since: (*nostr.Timestamp)(&[]int64{math.MinInt64}[0])},
			wantKinds: []any{int32(1)},
			wantSince: int32(minInt32),
		},
		{
			name:      "until at int64 max is clamped to int4 max",
			filter:    nostr.Filter{Kinds: []int{1}, Until: (*nostr.Timestamp)(&[]int64{math.MaxInt64}[0])},
			wantKinds: []any{int32(1)},
			wantUntil: int32(maxInt32),
		},
		{
			name:      "until at int64 min is clamped to int4 min",
			filter:    nostr.Filter{Kinds: []int{1}, Until: (*nostr.Timestamp)(&[]int64{math.MinInt64}[0])},
			wantKinds: []any{int32(1)},
			wantUntil: int32(minInt32),
		},
		{
			name:      "in-range since is kept",
			filter:    nostr.Filter{Kinds: []int{1}, Since: (*nostr.Timestamp)(&now)},
			wantKinds: []any{int32(1)},
			wantSince: int32(now),
		},
		{
			name:      "kind beyond int4 is excluded from the IN list",
			filter:    nostr.Filter{Kinds: []int{1, 3000000000}},
			wantKinds: []any{int32(1)},
		},
		{
			name:      "negative kind beyond int4 is excluded",
			filter:    nostr.Filter{Kinds: []int{1, math.MinInt32 - 1}},
			wantKinds: []any{int32(1)},
		},
		{
			name:      "all kinds beyond int4 match nothing",
			filter:    nostr.Filter{Kinds: []int{math.MaxInt32 + 1, math.MinInt32 - 1}, Since: (*nostr.Timestamp)(&now)},
			wantSince: int32(now),
			wantFalse: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query, params, err := testBackend().queryEventsSql(tt.filter, false)
			if err != nil {
				t.Fatalf("queryEventsSql() error = %v", err)
			}
			if tt.wantFalse && !strings.Contains(query, " WHERE false") {
				t.Errorf("query = %q, want a false condition for dropped kinds", query)
			}

			// bound kind params come first, then since, then until, then limit
			paramIndex := 0
			if tt.wantKinds != nil {
				for i, want := range tt.wantKinds {
					if got := params[paramIndex+i]; got != want {
						t.Errorf("kind param %d = %v (%T), want %v", i, got, got, want)
					}
				}
				paramIndex += len(tt.wantKinds)
			}
			if tt.wantSince != nil {
				if got := params[paramIndex]; got != tt.wantSince {
					t.Errorf("since param = %v (%T), want %v", got, got, tt.wantSince)
				}
				paramIndex++
			}
			if tt.wantUntil != nil {
				if got := params[paramIndex]; got != tt.wantUntil {
					t.Errorf("until param = %v (%T), want %v", got, got, tt.wantUntil)
				}
			}
		})
	}
}

func TestQueryEventsSqlCountUsesClampedParams(t *testing.T) {
	since := nostr.Timestamp(math.MaxInt64)
	query, params, err := testBackend().queryEventsSql(nostr.Filter{Since: &since}, true)
	if err != nil {
		t.Fatalf("queryEventsSql() error = %v", err)
	}
	if got := params[0]; got != int32(math.MaxInt32) {
		t.Errorf("count since param = %v (%T), want %v", got, got, int32(math.MaxInt32))
	}
	if len(params) != 2 { // since + limit
		t.Fatalf("params = %v, want since and limit", params)
	}
	if query == "" {
		t.Error("count query is empty")
	}
}

func TestClampToInt4(t *testing.T) {
	tests := []struct {
		name string
		in   int64
		want int32
	}{
		{name: "in range", in: 1764000000, want: 1764000000},
		{name: "int4 max", in: math.MaxInt32, want: math.MaxInt32},
		{name: "int4 min", in: math.MinInt32, want: math.MinInt32},
		{name: "int64 max", in: math.MaxInt64, want: math.MaxInt32},
		{name: "int64 min", in: math.MinInt64, want: math.MinInt32},
		{name: "one past int4 max", in: math.MaxInt32 + 1, want: math.MaxInt32},
		{name: "one past int4 min", in: math.MinInt32 - 1, want: math.MinInt32},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := clampToInt4(tt.in); got != tt.want {
				t.Errorf("clampToInt4(%d) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestQueryEventsSqlLimitStaysBounded(t *testing.T) {
	huge := int(1) << 62
	_, params, err := testBackend().queryEventsSql(nostr.Filter{Limit: huge}, false)
	if err != nil {
		t.Fatalf("queryEventsSql() error = %v", err)
	}
	if got := params[len(params)-1]; got != queryLimit {
		t.Errorf("limit param = %v, want QueryLimit %d", got, queryLimit)
	}
}
