/*
Copyright 2026 Mohan Raj.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// maxRate is the largest upload rate: 1024 GiB for each second.
	maxRate = 1 << 40
	// maxBurst is the largest number of bytes that the upload limit lets through at one time.
	// It is the size of 1 read of io.Copy.
	maxBurst = 32 << 10
)

// parseRate reads a rate in bytes for each second: digits with an optional suffix K, M or G,
// which are powers of 1024. An empty value and 0 give 0, which is no limit. The errors do not
// show the value, because it can hold control characters.
func parseRate(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	mult := int64(1)
	switch s[len(s)-1] {
	case 'K', 'k':
		mult = 1 << 10
	case 'M', 'm':
		mult = 1 << 20
	case 'G', 'g':
		mult = 1 << 30
	}
	digits := s
	if mult > 1 {
		digits = s[:len(s)-1]
	}
	notDigit := func(r rune) bool { return r < '0' || r > '9' }
	if digits == "" || strings.ContainsFunc(digits, notDigit) {
		return 0, errors.New("--max-upload-rate must be a number of bytes for each second, with an " +
			"optional suffix K, M or G: for example 900K")
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n > maxRate/mult {
		return 0, errors.New("--max-upload-rate is too large: the maximum is 1024G")
	}
	return n * mult, nil
}

// formatRate gives a rate in the format of parseRate, with the largest suffix that is exact.
func formatRate(rate int64) string {
	for _, u := range []struct {
		mult   int64
		suffix string
	}{{1 << 30, "G"}, {1 << 20, "M"}, {1 << 10, "K"}} {
		if rate >= u.mult && rate%u.mult == 0 {
			return strconv.FormatInt(rate/u.mult, 10) + u.suffix
		}
	}
	return strconv.FormatInt(rate, 10)
}

// bucket is a token bucket. One token is 1 byte. The bucket fills at rate tokens for each
// second, up to burst tokens. It is not safe for concurrent use.
type bucket struct {
	rate, burst, tokens float64
	last                time.Time
	now                 func() time.Time
	sleep               func(time.Duration) error
}

// newBucket makes a full bucket for rate bytes for each second. The burst is the data of
// 0.1 s, from 1 byte to maxBurst. now is the clock. sleep waits, and returns an error if the
// wait stops early.
func newBucket(rate int64, now func() time.Time, sleep func(time.Duration) error) *bucket {
	burst := float64(min(max(rate/10, 1), maxBurst))
	return &bucket{rate: float64(rate), burst: burst, tokens: burst, last: now(), now: now, sleep: sleep}
}

// take removes n tokens, with n not larger than the burst. If the bucket has fewer tokens,
// take waits until the fill rate pays for them.
func (b *bucket) take(n int) error {
	t := b.now()
	if d := t.Sub(b.last); d > 0 {
		b.tokens = min(b.burst, b.tokens+float64(d.Nanoseconds())*b.rate/1e9)
	}
	b.last = t
	b.tokens -= float64(n)
	if b.tokens >= 0 {
		return nil
	}
	return b.sleep(time.Duration(math.Ceil(-b.tokens * 1e9 / b.rate)))
}

// limitedReader gives the data of r at the rate of b at most. One Read gives a burst at most,
// so the data goes out in small parts and not in one large block.
type limitedReader struct {
	r io.Reader
	b *bucket
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if burst := int(l.b.burst); len(p) > burst {
		p = p[:burst]
	}
	n, err := l.r.Read(p)
	if n > 0 {
		if werr := l.b.take(n); werr != nil {
			// The wait stopped because the tunnel ends. Do not send the data.
			return 0, werr
		}
	}
	return n, err
}

// sleepUntil returns a sleep function for a bucket. The wait stops early when ctx ends.
func sleepUntil(ctx context.Context) func(time.Duration) error {
	return func(d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
