package relay

import (
	"context"
	"fmt"
	"math"

	"github.com/azuki774/khatru-redbean/internal/nostr"
	"github.com/azuki774/khatru-redbean/internal/relay/engine"
	"go.uber.org/zap"
)

func (i *instance) RestrictCountry(ctx context.Context, event *nostr.Event) (reject bool, msg string) {
	if i.CountryOnly == "" {
		return false, "" // 未設定なら無条件OK
	}

	conn := engine.GetConnection(ctx)
	if conn == nil {
		zap.S().Warnw("connection information not available, rejecting event", "countryOnly", i.CountryOnly)
		return true, "blocked: unable to verify country information"
	}
	country := conn.Request.Header.Get("CF-IPCountry")

	// Please set the Cloudflare country tag here to restrict access to a specific country.
	if country != i.CountryOnly {
		return true, fmt.Sprintf("blocked: only access from %v is allowed", i.CountryOnly)
	}
	return false, ""
}

// validateInt4Range rejects events whose created_at or kind cannot be stored
// in the PostgreSQL integer (int4) columns. The write path cannot clamp these
// values because they are covered by the event ID: clamping would break
// CheckID. The "invalid:" prefix marks the rejection as permanent so clients
// do not retry, and no raw database error string leaks to the client.
func validateInt4Range(_ context.Context, evt *nostr.Event) (reject bool, msg string) {
	if evt.CreatedAt > math.MaxInt32 || evt.CreatedAt < math.MinInt32 {
		return true, "invalid: created_at is out of range"
	}
	if int64(evt.Kind) > math.MaxInt32 || int64(evt.Kind) < math.MinInt32 {
		return true, "invalid: kind is out of range"
	}
	return false, ""
}
