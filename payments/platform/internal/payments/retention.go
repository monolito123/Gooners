package payments

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
)

// RetentionHour is when (Brasília time) what need not be kept any longer is deleted, off peak.
const RetentionHour = 3

// DeleteOld deletes what the platform need not keep any longer (docs/04 §4.7). One kind that fails
// does not keep the others, and the job runs again the next minute.
func (s *Service) DeleteOld(ctx context.Context, now time.Time) error {
	var failed error
	for _, x := range []struct {
		what   string
		delete func(context.Context, time.Time) (int64, error)
	}{
		{"card numbers", s.PurgeCards},
		{"names in crypto transfers", s.RedactTravelRule},
		{"documents of ended disputes", s.PurgeDisputeFiles},
		{"fraud assessments", s.PurgeRiskAssessments},
		{"webhooks", func(ctx context.Context, now time.Time) (int64, error) { return webhooks.Purge(ctx, s.pool, now) }},
		{"copies of Nostr events", s.PurgeNostrDeliveries},
		{"test sales", s.PurgeTestSales},
	} {
		n, err := x.delete(ctx, now)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", x.what, err))
		} else if n > 0 {
			s.log.Info("deleted what is kept no longer", "what", x.what, "count", n)
		}
	}
	return failed
}
