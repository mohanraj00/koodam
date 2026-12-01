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
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/streaming/pkg/httpstream"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

// fakeClock is a clock for a bucket. sleep moves the time and records the wait.
type fakeClock struct {
	t      time.Time
	sleeps []time.Duration
	err    error
}

func (c *fakeClock) now() time.Time { return c.t }
func (c *fakeClock) sleep(d time.Duration) error {
	if c.err != nil {
		return c.err
	}
	c.sleeps = append(c.sleeps, d)
	c.t = c.t.Add(d)
	return nil
}
func (c *fakeClock) total() time.Duration {
	var sum time.Duration
	for _, d := range c.sleeps {
		sum += d
	}
	return sum
}

func TestParseRate(t *testing.T) {
	good := map[string]int64{"": 0, "0": 0, "0K": 0, "1": 1, "900K": 900 << 10, "900k": 900 << 10,
		"2M": 2 << 20, "2m": 2 << 20, "1G": 1 << 30, "1g": 1 << 30, "1024G": 1 << 40, "0900": 900}
	for in, want := range good {
		if got, err := parseRate(in); err != nil || got != want {
			t.Errorf("%q: got %d, %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"K", "-1", "+1", "1.5M", "900KB", "900 K", "1T", "0x10", "1e6", "1_000",
		" 1", "1\x1b[31m", "1025G", "1099511627777", "99999999999999999999", "9223372036854775807G"} {
		got, err := parseRate(in)
		if err == nil || got != 0 {
			t.Errorf("%q: got %d, %v, want an error", in, got, err)
			continue
		}
		if !strings.HasPrefix(err.Error(), "--max-upload-rate ") || strings.ContainsRune(err.Error(), '\x1b') {
			t.Errorf("%q: error %q does not name the flag, or shows the value", in, err)
		}
	}
}

// TestFormatRate checks that parseRate reads each value that formatRate writes.
func TestFormatRate(t *testing.T) {
	for rate, want := range map[int64]string{1: "1", 1000: "1000", 1 << 10: "1K", 900 << 10: "900K",
		1500 << 10: "1500K", 2 << 20: "2M", 3 << 30: "3G", maxRate: "1024G", 1<<20 + 1: "1048577"} {
		got := formatRate(rate)
		if back, err := parseRate(got); got != want || err != nil || back != rate {
			t.Errorf("%d: got %q, which parses to %d, %v; want %q", rate, got, back, err, want)
		}
	}
}

// TestProxyCommandUploadRate checks the position and the format of the flag in the ProxyCommand.
func TestProxyCommandUploadRate(t *testing.T) {
	if onWindows {
		t.Skip("Windows uses double quotes")
	}
	got, err := proxyCommand(binKoodam, "kind", "/k.yaml", "a/main", 900<<10)
	want := `'/bin/koodam' --context 'kind' --kubeconfig '/k.yaml' tunnel --max-upload-rate 900K a/main`
	if err != nil || got != want {
		t.Errorf("proxyCommand: got %s, %v\nwant %s", got, err, want)
	}
}

// TestSSHSetupUploadRate checks that koodam ssh setup writes --max-upload-rate into the host
// entry, that a setup with no flag removes it, and that a bad value changes nothing.
func TestSSHSetupUploadRate(t *testing.T) {
	p, _ := sshHome(t)
	t.Setenv("KUBECONFIG", "")
	kube := newKube(t, nil, testWorkspace(hostKey, corev1beta1.WorkspaceRunning))
	e := &env{kube: kube, namespace: testNS, context: "kind-rate"}
	target := testNS + "/" + wsName

	out, err := runSSHEnv(e, "", "ssh", "setup", wsName, "--yes", "--max-upload-rate", "nine")
	if err == nil || !strings.Contains(out+err.Error(), "--max-upload-rate must be a number") {
		t.Fatalf("setup with a bad rate: err %v\n%s", err, out)
	}
	if _, statErr := os.Stat(p.hostFile()); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("setup with a bad rate wrote the host file: %v", statErr)
	}

	if out, err := runSSHEnv(e, "", "ssh", "setup", wsName, "--yes", "--max-upload-rate", "921600"); err != nil {
		t.Fatalf("setup with a rate: %v\n%s", err, out)
	}
	wantAll(t, read(t, p.hostFile()), " --context 'kind-rate' tunnel --max-upload-rate 900K "+target+"\n")
	// The host file with the flag gives the same entry to the other commands.
	if targets, err := readEntries(p.hostFile()); err != nil || !slices.Contains(targets, target) {
		t.Errorf("readEntries: %v, %v, want %s", targets, err, target)
	}

	for _, args := range [][]string{{"--max-upload-rate", "0"}, {}} {
		if out, err := runSSHEnv(e, "", append([]string{"ssh", "setup", wsName, "--yes"}, args...)...); err != nil {
			t.Fatalf("setup %v: %v\n%s", args, err, out)
		}
		host := read(t, p.hostFile())
		wantAll(t, host, " --context 'kind-rate' tunnel "+target+"\n")
		if strings.Contains(host, "--max-upload-rate") {
			t.Errorf("setup %v kept the limit:\n%s", args, host)
		}
	}
}

// TestBucket checks the token arithmetic with a fake clock.
func TestBucket(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	b := newBucket(1000, c.now, c.sleep)
	if b.burst != 100 {
		t.Fatalf("burst %v, want 100 (0.1 s of data)", b.burst)
	}
	// The full bucket pays for the first burst.
	if err := b.take(100); err != nil || len(c.sleeps) != 0 {
		t.Fatalf("first take: err %v, sleeps %v, want no wait", err, c.sleeps)
	}
	// The bucket is empty, so 100 bytes at 1000 B/s wait 0.1 s.
	if err := b.take(100); err != nil || len(c.sleeps) != 1 || c.sleeps[0] != 100*time.Millisecond {
		t.Fatalf("second take: err %v, sleeps %v, want 1 wait of 100ms", err, c.sleeps)
	}
	// The wait paid the debt. 30 ms more give 30 tokens, so 50 bytes wait 20 ms.
	c.t = c.t.Add(30 * time.Millisecond)
	if err := b.take(50); err != nil || len(c.sleeps) != 2 || c.sleeps[1] != 20*time.Millisecond {
		t.Fatalf("third take: err %v, sleeps %v, want a second wait of 20ms", err, c.sleeps)
	}
	// A long idle time fills the bucket only to the burst.
	c.t = c.t.Add(time.Hour)
	if err := b.take(100); err != nil || len(c.sleeps) != 2 {
		t.Fatalf("take after idle: err %v, sleeps %v, want no wait", err, c.sleeps)
	}
	if err := b.take(1); err != nil || len(c.sleeps) != 3 || c.sleeps[2] != time.Millisecond {
		t.Fatalf("take after the burst: err %v, sleeps %v, want a third wait of 1ms", err, c.sleeps)
	}
	c.err = context.Canceled
	if err := b.take(100); !errors.Is(err, context.Canceled) {
		t.Fatalf("take with a stopped wait: err %v, want context.Canceled", err)
	}
}

func TestBucketBurst(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	for rate, want := range map[int64]float64{1: 1, 9: 1, 10: 1, 25: 2, 900 << 10: maxBurst, 320 << 10: maxBurst,
		100 << 10: 10240, maxRate: maxBurst} {
		if b := newBucket(rate, c.now, c.sleep); b.burst != want || b.tokens != want {
			t.Errorf("rate %d: burst %v, tokens %v, want %v", rate, b.burst, b.tokens, want)
		}
	}
}

// TestLimitedReader checks that the reader gives all the data, in parts of a burst at most,
// and that the waits agree with the rate.
func TestLimitedReader(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	const rate, size = 100 << 10, 1 << 20
	data := bytes.Repeat([]byte("koodam"), size/6+1)[:size]
	l := &limitedReader{r: bytes.NewReader(data), b: newBucket(rate, c.now, c.sleep)}
	burst := int(l.b.burst)
	var got bytes.Buffer
	buf := make([]byte, 32<<10)
	for {
		n, err := l.Read(buf)
		if n > burst {
			t.Fatalf("a read gave %d bytes, more than the burst %d", n, burst)
		}
		got.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatalf("the reader gave %d bytes that are not the %d input bytes", got.Len(), size)
	}
	// The first burst is free. The remaining bytes wait for the rate.
	want := time.Duration(float64(size-burst) / rate * float64(time.Second))
	if d := c.total() - want; d < 0 || d > time.Millisecond {
		t.Errorf("total wait %v, want %v", c.total(), want)
	}
}

// TestLimitedReaderStop checks that the reader gives no data after the wait stops early.
func TestLimitedReaderStop(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0), err: context.Canceled}
	l := &limitedReader{r: strings.NewReader(strings.Repeat("a", 1000)), b: newBucket(1000, c.now, c.sleep)}
	buf := make([]byte, 1000)
	if n, err := l.Read(buf); n != 100 || err != nil {
		t.Fatalf("first read: %d, %v, want 100 bytes from the full bucket", n, err)
	}
	if n, err := l.Read(buf); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("second read: %d, %v, want 0 bytes and context.Canceled", n, err)
	}
}

func TestSleepUntil(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sleep := sleepUntil(ctx)
	if err := sleep(time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	cancel()
	if err := sleep(time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("sleep after cancel: %v, want context.Canceled", err)
	}
}

// runTunnelArgs runs "koodam tunnel" with args and stdin in. It returns stdout and stderr apart.
func runTunnelArgs(t *testing.T, dial dialFunc, in string, args ...string) (string, string, error) {
	t.Helper()
	e := &env{clientset: kubefake.NewClientset(workspacePod(corev1.PodRunning)), namespace: testNS, dial: dial}
	root := newRoot(func() (*env, error) { return e, nil })
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	root.SetIn(strings.NewReader(in))
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetArgs(append([]string{"tunnel"}, args...))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root.SetContext(ctx)
	err := root.Execute()
	return out.String(), errOut.String(), err
}

// TestTunnelUploadRate checks that the tunnel with --max-upload-rate sends all of stdin, and
// that the upload takes the time of the rate.
func TestTunnelUploadRate(t *testing.T) {
	c := newFakeConn("")
	dial := func(context.Context, string, string) (httpstream.Connection, error) { return c, nil }
	// 300 bytes at 1000 B/s with a burst of 100: the last 200 bytes take 0.2 s.
	in := strings.Repeat("u", 300)
	start := time.Now()
	out, errOut, err := runTunnelArgs(t, dial, in, "--max-upload-rate", "1000", tunnelTarget)
	if err != nil {
		t.Fatalf("tunnel: %v (stderr %q)", err, errOut)
	}
	<-c.done
	if d := time.Since(start); d < 190*time.Millisecond {
		t.Errorf("the upload took %v, want 0.2 s or more", d)
	}
	if out != sshBanner || c.got.String() != in {
		t.Errorf("stdout %q, remote got %d bytes, want the banner and the %d bytes of stdin", out, c.got.Len(), len(in))
	}
}

// TestTunnelUploadRateFlag checks that a bad rate fails before the connection, and that a
// rate of 0 sets no limit.
func TestTunnelUploadRateFlag(t *testing.T) {
	for _, rate := range []string{"fast", "-5", "1.5M", "2000G", "1\x1b[31mK"} {
		dialed := false
		dial := func(context.Context, string, string) (httpstream.Connection, error) {
			dialed = true
			return nil, errors.New("no dial")
		}
		out, errOut, err := runTunnelArgs(t, dial, "", "--max-upload-rate="+rate, tunnelTarget)
		if err == nil || dialed || out != "" {
			t.Errorf("%q: got err %v, dialed %v, stdout %q, want an error before the dial", rate, err, dialed, out)
		}
		if !strings.Contains(errOut, "--max-upload-rate") || strings.ContainsRune(errOut, '\x1b') {
			t.Errorf("%q: stderr %q does not name the flag, or shows a control character", rate, errOut)
		}
	}
	c := newFakeConn("")
	dial := func(context.Context, string, string) (httpstream.Connection, error) { return c, nil }
	in := strings.Repeat("u", 1<<20)
	start := time.Now()
	if _, errOut, err := runTunnelArgs(t, dial, in, "--max-upload-rate", "0", tunnelTarget); err != nil {
		t.Fatalf("tunnel with rate 0: %v (stderr %q)", err, errOut)
	}
	<-c.done
	if d := time.Since(start); c.got.Len() != len(in) || d > 5*time.Second {
		t.Errorf("rate 0: remote got %d bytes in %v, want %d bytes with no limit", c.got.Len(), d, len(in))
	}
}
