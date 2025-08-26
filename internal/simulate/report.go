// internal/simulate/report.go
//
// Prints a run. Every number here comes from the Result passed in; nothing is
// hardcoded and nothing is filled in when a field is empty.
//
// Percentages shown in the table are derived from the authoritative bps values
// for display only, using integer arithmetic.

package simulate

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/mamonet/take-rate-controller/internal/money"
)

// sparkChars runs low to high. ASCII by default so the output survives a
// terminal with no unicode font and a CI log.
var sparkChars = []byte("_.-~=*#")

// Report writes the convergence table and sparklines for a run.
func Report(w io.Writer, res *Result) {
	if res == nil {
		return
	}

	fmt.Fprintf(w, "run: seed=%d workers=%d transactions=%d\n\n", res.Seed, res.Workers, res.Transactions)

	names := make([]string, 0, len(res.Segments))
	for name := range res.Segments {
		names = append(names, name)
	}
	sort.Strings(names)

	writeTable(w, res, names)
	fmt.Fprintln(w)
	writeSparklines(w, res, names)
	fmt.Fprintln(w)
	writeSummary(w, res)
}

func writeTable(w io.Writer, res *Result, names []string) {
	fmt.Fprintf(w, "%-20s %8s %10s %10s %8s %10s %9s %9s\n",
		"SEGMENT", "COUNT", "TARGET", "EFFECTIVE", "GAP", "PROTECTED", "CLAMPED", "FALLBACK")
	fmt.Fprintln(w, strings.Repeat("-", 92))

	for _, name := range names {
		s := res.Segments[name]
		gap := s.TargetBps - s.EffectiveBps
		fmt.Fprintf(w, "%-20s %8d %10s %10s %8s %10s %9s %9s\n",
			truncate(name, 20),
			s.Count,
			pct(s.TargetBps),
			pct(s.EffectiveBps),
			signedBps(gap),
			pctBps(shareBps(s.Protected, s.Count)),
			pctBps(shareBps(s.Clamped, s.Count)),
			pctBps(shareBps(s.Fallback, s.Count)),
		)
	}
}

// writeSparklines draws effective rate over the run against a flat target line,
// scaled per segment across the observed range so small movements stay visible.
func writeSparklines(w io.Writer, res *Result, names []string) {
	fmt.Fprintln(w, "effective vs target over the run (low to high, per-segment scale)")
	fmt.Fprintln(w, strings.Repeat("-", 92))

	for _, name := range names {
		s := res.Segments[name]
		if len(s.Series) == 0 {
			fmt.Fprintf(w, "%-20s (no samples)\n", truncate(name, 20))
			continue
		}
		lo, hi := seriesRange(s)
		fmt.Fprintf(w, "%-20s eff %s  [%s .. %s] target %s\n",
			truncate(name, 20),
			sparkline(s, lo, hi),
			pct(lo), pct(hi), pct(s.TargetBps))
	}
}

// seriesRange is the min and max across the effective series and the target, so
// the target line sits inside the drawn band.
func seriesRange(s *SegmentResult) (money.BasisPoints, money.BasisPoints) {
	lo, hi := s.TargetBps, s.TargetBps
	for _, p := range s.Series {
		if p.EffectiveBps < lo {
			lo = p.EffectiveBps
		}
		if p.EffectiveBps > hi {
			hi = p.EffectiveBps
		}
	}
	return lo, hi
}

func sparkline(s *SegmentResult, lo, hi money.BasisPoints) string {
	span := int64(hi - lo)
	var b strings.Builder
	b.Grow(len(s.Series))
	for _, p := range s.Series {
		if span <= 0 {
			// Flat series: everything sits on the target.
			b.WriteByte(sparkChars[len(sparkChars)/2])
			continue
		}
		idx := int64(p.EffectiveBps-lo) * int64(len(sparkChars)-1) / span
		if idx < 0 {
			idx = 0
		}
		if idx > int64(len(sparkChars)-1) {
			idx = int64(len(sparkChars) - 1)
		}
		b.WriteByte(sparkChars[idx])
	}
	return b.String()
}

func writeSummary(w io.Writer, res *Result) {
	fmt.Fprintln(w, "overall")
	fmt.Fprintln(w, strings.Repeat("-", 92))
	fmt.Fprintf(w, "  protected share  %s\n", pctBps(res.ProtectedShareBps()))
	fmt.Fprintf(w, "  clamped share    %s\n", pctBps(res.ClampedShareBps()))
	fmt.Fprintf(w, "  fallback share   %s\n", pctBps(res.FallbackShareBps()))

	if len(res.Latencies) > 0 {
		fmt.Fprintf(w, "  decision latency p50 %v  p95 %v  p99 %v  max %v\n",
			res.LatencyPercentile(50),
			res.LatencyPercentile(95),
			res.LatencyPercentile(99),
			res.Latencies[len(res.Latencies)-1],
		)
	}
}

// pct renders bps as a display percentage. Integer arithmetic, display only.
func pct(bps money.BasisPoints) string {
	return pctBps(int64(bps))
}

func pctBps(bps int64) string {
	neg := bps < 0
	if neg {
		bps = -bps
	}
	s := fmt.Sprintf("%d.%02d%%", bps/100, bps%100)
	if neg {
		return "-" + s
	}
	return s
}

func signedBps(bps money.BasisPoints) string {
	if bps > 0 {
		return "+" + fmt.Sprintf("%dbp", int(bps))
	}
	return fmt.Sprintf("%dbp", int(bps))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}
