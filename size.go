package main

import (
	"fmt"
	"strconv"
	"strings"
)

// sizeValue is a flag.Value that accepts "20GiB", "500MB" or plain bytes, so a
// systemd unit can say -quota 20GiB instead of 21474836480.
type sizeValue int64

func (s *sizeValue) String() string { return humanSize(int64(*s)) }

func (s *sizeValue) Set(v string) error {
	n, err := parseSize(v)
	if err != nil {
		return err
	}
	*s = sizeValue(n)
	return nil
}

var sizeSuffixes = []struct {
	suffix string
	mult   float64
}{
	// Binary first: "20GiB" must not be read as 20 gigabytes.
	{"kib", 1 << 10}, {"mib", 1 << 20}, {"gib", 1 << 30}, {"tib", 1 << 40},
	{"kb", 1e3}, {"mb", 1e6}, {"gb", 1e9}, {"tb", 1e12},
	{"k", 1 << 10}, {"m", 1 << 20}, {"g", 1 << 30}, {"t", 1 << 40},
	{"b", 1},
}

func parseSize(v string) (int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, fmt.Errorf("empty size")
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("size must not be negative: %q", v)
		}
		return n, nil
	}

	lower := strings.ToLower(v)
	for _, s := range sizeSuffixes {
		if !strings.HasSuffix(lower, s.suffix) {
			continue
		}
		num := strings.TrimSpace(lower[:len(lower)-len(s.suffix)])
		f, err := strconv.ParseFloat(num, 64)
		if err != nil || f < 0 {
			return 0, fmt.Errorf("bad size %q", v)
		}
		return int64(f * s.mult), nil
	}
	return 0, fmt.Errorf("bad size %q (try 100MiB, 500MB or 104857600)", v)
}
