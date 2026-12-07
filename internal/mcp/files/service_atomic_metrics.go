package files

import (
	"context"
	"time"

	"github.com/Laisky/zap"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	fileIOAdmissionRefusals = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fileio_admission_refusals_total",
		Help: "FileIO admission refusals by bounded reason.",
	}, []string{"reason"})
	fileIOAtomicReceipts = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "fileio_atomic_retained_receipts",
		Help: "All retained FileIO commit receipts, including those pending expiry cleanup.",
	})
	fileIOAtomicClocks = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "fileio_atomic_namespace_clock_rows",
		Help: "Tracked FileIO namespace clock rows.",
	})
	fileIOAtomicEpochRotations = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "fileio_atomic_namespace_epoch_rotations",
		Help: "Total committed namespace epoch rotations retained in the database.",
	})
)

func recordFileIOAdmissionRefusal(kind string) {
	fileIOAdmissionRefusals.WithLabelValues(kind).Inc()
}

// runAtomicMetadataMaintenance shares the FileIO worker lifetime. It scans
// only one small metadata row per tenant for metrics, not file/receipt rows.
func (s *Service) runAtomicMetadataMaintenance(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		s.sampleAtomicMetadata(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) sampleAtomicMetadata(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for range 16 {
		n, err := s.sweepAtomicReceipts(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.logger.Warn("FileIO atomic receipt cleanup failed", zap.Error(err))
			}
			break
		}
		if n == 0 {
			break
		}
	}
	var receipts, clocks, rotations float64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(sum(receipt_count), 0),
		COALESCE(sum(clock_count), 0), COALESCE(sum(epoch - 1), 0) FROM mcp_file_atomic_tenants`).
		Scan(&receipts, &clocks, &rotations)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Warn("FileIO atomic metadata metrics unavailable", zap.Error(err))
		}
		return
	}
	fileIOAtomicReceipts.Set(receipts)
	fileIOAtomicClocks.Set(clocks)
	fileIOAtomicEpochRotations.Set(rotations)
}
