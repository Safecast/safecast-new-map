package baggage

import "testing"

// log builds a 5 s log of the given readings.
func log(doses ...float64) ([]int64, []float64) {
	dates := make([]int64, len(doses))
	for i := range dates {
		dates[i] = 1000 + int64(i)*5
	}
	return dates, doses
}

func repeat(v float64, n int) (out []float64) {
	for range n {
		out = append(out, v)
	}
	return out
}

func join(parts ...[]float64) (out []float64) {
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func count(doses []float64) (n int) {
	for _, f := range Detect(log(doses...)) {
		if f {
			n++
		}
	}
	return n
}

func TestDetect(t *testing.T) {
	quiet := repeat(0.1, 30)
	ramp := []float64{0.1, 1.6, 3.2, 4.8, 6.4, 8, 9.6, 11.2, 12.8, 14.4, 16, 17.6, 19.2}
	cases := []struct {
		name  string
		doses []float64
		want  int
	}{
		{"scanner block", join(quiet, repeat(21.4, 12), quiet), 12},
		{"part-filled edges", join(quiet, []float64{19.6}, repeat(41.4, 10), []float64{18}, quiet), 12},
		{"block at the start of the log", join(repeat(9, 12), quiet), 12},
		{"gradual approach and leaving", join(quiet, ramp, repeat(20, 12), []float64{18, 16, 14, 12, 10, 8, 6, 4, 2}, quiet), 0},
		{"two bags in a row", join(quiet, repeat(39.5, 11), repeat(70, 2), repeat(31.7, 11), quiet), 24},
		{"stays high", join(quiet, repeat(20, 60), quiet), 0},
		{"weak", join(quiet, repeat(0.4, 12), quiet), 0},
		{"nothing to compare with", repeat(20, 12), 0},
	}
	for _, c := range cases {
		if got := count(c.doses); got != c.want {
			t.Errorf("%s: flagged %d, want %d", c.name, got, c.want)
		}
	}
}
