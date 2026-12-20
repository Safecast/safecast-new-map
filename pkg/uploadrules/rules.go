// Package uploadrules decides whether an uploaded log is auto-accepted or held
// for admin review. Thresholds come from a backtest against ~6.7k logs that
// api.safecast.org humans approved or rejected (Dec 2026). Nothing here rejects
// data for being high: high readings only hold, since they can be real.
package uploadrules

import (
	"math"
	"sort"
	"time"

	"safecast-new-map/pkg/database"
)

const (
	MinPoints        = 30
	MinPointsRTTrip  = 10   // bGeigieZen real-time trips can be short; the Zen itself drops trips under 2 lines
	MaxNoLocation    = 0.05 // share of data lines with no usable time/location
	MaxNoGPSFix      = 0.50 // share of points whose GPS flag is not valid
	MaxBadLines      = 0.05 // share of data lines that failed to parse
	MaxBadDates      = 0.01 // share of points before 2010 or >24h in the future
	MaxJumpFrac      = 0.01 // share of steps faster than JumpSpeed
	JumpSpeed        = 70.0 // m/s
	MaxZeroFrac      = 0.50
	MaxCPMInvalid    = 0.50
	HighDoseP99      = 3.0 // µSv/h (~1000 CPM on a 334 cpm/µSv/h tube)
	HighVsAreaFactor = 3.0 // high only if p99 > factor × area baseline
	cpmPerMicroSv    = 334.0
	minValidTS       = 1262304000 // 2010-01-01 UTC
)

// Reason codes stored with a held upload.
const (
	TooFewPoints = "too_few_points"
	NoLocation   = "no_location"
	NoGPSFix     = "no_gps_fix"
	BadLines     = "bad_lines"
	BadDates     = "bad_dates"
	GPSJumps     = "gps_jumps"
	MostlyZero   = "mostly_zero"
	CPMInvalid   = "cpm_invalid"
	HighReading  = "high_reading" // flagged separately: may be a real event
)

// Stats are parser-level counts that cannot be recovered from markers.
type Stats struct {
	DataLines  int  // data lines seen, including ones dropped
	BadLines   int  // unparsable data lines
	NoLocation int  // dropped for missing time or lat/lon
	GPSInvalid int  // points whose GPS-valid flag is not 'A'
	CPMInvalid int  // points whose CPM-valid flag is not 'A'
	RTTrip     bool // header says "# Mode: Real-time trip" (bGeigieZen rt-drive)
}

// Context supplies what the database knows. Either func may be nil.
type Context struct {
	// AreaP99 returns the p99 dose rate (µSv/h) of existing markers around the
	// point; ok=false when there is no baseline.
	AreaP99 func(lat, lon float64) (p99 float64, ok bool)
	// Corroborated reports whether other uploads (different device/user, not
	// realtime sensors) show elevated readings near the point recently.
	Corroborated func(lat, lon float64, minDose float64, since time.Time) bool
	Now          time.Time
}

type Result struct {
	Hold          bool
	HighRadiation bool // raise priority alert
	Reasons       []string
}

func Evaluate(markers []database.Marker, st Stats, c Context) Result {
	var r Result
	add := func(code string) { r.Reasons = append(r.Reasons, code) }
	n := len(markers)
	minPts := MinPoints
	if st.RTTrip {
		minPts = MinPointsRTTrip
	}
	if n < minPts {
		add(TooFewPoints)
	}
	lines := st.DataLines
	if lines < n {
		lines = n
	}
	if lines > 0 {
		f := func(x int) float64 { return float64(x) / float64(lines) }
		if f(st.NoLocation) > MaxNoLocation {
			add(NoLocation)
		}
		if f(st.GPSInvalid) > MaxNoGPSFix {
			add(NoGPSFix)
		}
		if f(st.BadLines) > MaxBadLines {
			add(BadLines)
		}
		if f(st.CPMInvalid) > MaxCPMInvalid {
			add(CPMInvalid)
		}
	}
	if n > 0 {
		now := c.Now
		if now.IsZero() {
			now = time.Now()
		}
		maxTS := now.Add(24 * time.Hour).Unix()
		bad, zero := 0, 0
		for _, m := range markers {
			if m.Date < minValidTS || m.Date > maxTS {
				bad++
			}
			if m.DoseRate == 0 {
				zero++
			}
		}
		if float64(bad)/float64(n) > MaxBadDates {
			add(BadDates)
		}
		if float64(zero)/float64(n) > MaxZeroFrac {
			add(MostlyZero)
		}
		if jumpFrac(markers) > MaxJumpFrac {
			add(GPSJumps)
		}
		if p99, lat, lon := doseP99(markers); p99 > HighDoseP99 && !explained(p99, lat, lon, c, now) {
			add(HighReading)
			r.HighRadiation = true
		}
	}
	r.Hold = len(r.Reasons) > 0
	return r
}

// explained: high readings are fine when the area is already high or other
// uploads corroborate.
func explained(p99, lat, lon float64, c Context, now time.Time) bool {
	if c.AreaP99 != nil {
		if base, ok := c.AreaP99(lat, lon); ok && p99 <= base*HighVsAreaFactor {
			return true
		}
	}
	if c.Corroborated != nil && c.Corroborated(lat, lon, HighDoseP99, now.Add(-7*24*time.Hour)) {
		return true
	}
	return false
}

func doseP99(ms []database.Marker) (p99, lat, lon float64) {
	d := make([]float64, 0, len(ms))
	la := make([]float64, 0, len(ms))
	lo := make([]float64, 0, len(ms))
	for _, m := range ms {
		d = append(d, m.DoseRate)
		la = append(la, m.Lat)
		lo = append(lo, m.Lon)
	}
	sort.Float64s(la)
	sort.Float64s(lo)
	sort.Float64s(d)
	return d[int(0.99*float64(len(d)-1))], la[len(la)/2], lo[len(lo)/2]
}

func jumpFrac(ms []database.Marker) float64 {
	s := append([]database.Marker(nil), ms...)
	sort.Slice(s, func(i, j int) bool { return s[i].Date < s[j].Date })
	steps, jumps := 0, 0
	for i := 1; i < len(s); i++ {
		dt := float64(s[i].Date - s[i-1].Date)
		if dt <= 0 {
			continue
		}
		steps++
		if haversine(s[i-1].Lat, s[i-1].Lon, s[i].Lat, s[i].Lon)/dt > JumpSpeed {
			jumps++
		}
	}
	if steps == 0 {
		return 0
	}
	return float64(jumps) / float64(steps)
}

func haversine(la1, lo1, la2, lo2 float64) float64 {
	const r, p = 6371000.0, math.Pi / 180
	a := math.Pow(math.Sin((la2-la1)*p/2), 2) + math.Cos(la1*p)*math.Cos(la2*p)*math.Pow(math.Sin((lo2-lo1)*p/2), 2)
	return 2 * r * math.Asin(math.Sqrt(a))
}

// CPMToDose converts CPM to µSv/h with the default tube factor.
func CPMToDose(cpm float64) float64 { return cpm / cpmPerMicroSv }
