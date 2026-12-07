package simulator

import (
	"context"
	"math"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/localhots/blip/noctx/log"

	"github.com/localhots/SimulaTR69/datamodel"
	"github.com/localhots/SimulaTR69/rpc"
)

// Simulated diagnostics.
//
// When the ACS sets DiagnosticsState to "Requested" on a ping, download or
// upload diagnostics object, the simulator pretends to run the test once the
// session is over: it waits for a plausible amount of time, writes the result
// parameters and informs the ACS with the "8 DIAGNOSTICS COMPLETE" event.
//
// Supported objects (any datamodel prefix):
//   - IPPing, IPPingDiagnostics (TR-181 / TR-098 / TR-106 ping)
//   - DownloadDiagnostics, UploadDiagnostics (TR-143 throughput tests)

type diagnosticKind int

const (
	diagnosticPing diagnosticKind = iota + 1
	diagnosticDownload
	diagnosticUpload
)

func (k diagnosticKind) String() string {
	switch k {
	case diagnosticPing:
		return "ping"
	case diagnosticDownload:
		return "download"
	case diagnosticUpload:
		return "upload"
	default:
		return "unknown"
	}
}

const (
	diagnosticsStateParam = "DiagnosticsState"
	diagnosticsRequested  = "Requested"

	// Maximum time a simulated diagnostic keeps the simulator busy.
	maxDiagnosticDuration = 15 * time.Second
	// Download size used when the URL does not tell it (e.g. ".../20MB.file").
	defaultDownloadBytes = 20 * 1000 * 1000
	// Extra bytes on the wire (HTTP and TCP/IP headers) over the test payload.
	transferOverhead = 0.02
	// Variation applied to the configured speeds and round trip time.
	diagnosticNoise = 0.15

	diagnosticTimeLayout = "2006-01-02T15:04:05.000000Z"
)

var downloadSizeInURL = regexp.MustCompile(`(?i)(\d+)\s*(KB|MB|GB)`)

type requestedDiagnostic struct {
	kind   diagnosticKind
	object string // object path without the trailing dot
}

// requestedDiagnostics returns the diagnostics that the given parameters ask
// to run, one per object.
func requestedDiagnostics(params []datamodel.Parameter) []requestedDiagnostic {
	var res []requestedDiagnostic
	seen := map[string]bool{}
	for _, p := range params {
		object, ok := strings.CutSuffix(p.Path, "."+diagnosticsStateParam)
		if !ok || p.Value != diagnosticsRequested || seen[object] {
			continue
		}
		kind, ok := diagnosticKindOf(object)
		if !ok {
			continue
		}
		seen[object] = true
		res = append(res, requestedDiagnostic{kind: kind, object: object})
	}
	return res
}

func diagnosticKindOf(object string) (diagnosticKind, bool) {
	switch object[strings.LastIndex(object, ".")+1:] {
	case "IPPing", "IPPingDiagnostics":
		return diagnosticPing, true
	case "DownloadDiagnostics":
		return diagnosticDownload, true
	case "UploadDiagnostics":
		return diagnosticUpload, true
	default:
		return 0, false
	}
}

// scheduleDiagnostic runs the diagnostic after the current session and then
// asks for a new session with the DIAGNOSTICS COMPLETE event.
func (s *Simulator) scheduleDiagnostic(ctx context.Context, d requestedDiagnostic) {
	task := func() taskFn {
		s.runDiagnostic(ctx, d)
		select {
		case s.pendingEvents <- rpc.EventDiagnosticsComplete:
		default:
			s.logger.Warn(ctx, "Event queue is full, dropping diagnostics complete event", log.F{"object": d.object})
		}
		return nil
	}
	select {
	case s.tasks <- task:
		s.logger.Info(ctx, "Diagnostics requested", log.F{"kind": d.kind.String(), "object": d.object})
	default:
		s.logger.Warn(ctx, "Task queue is full, dropping diagnostics request", log.F{"object": d.object})
	}
}

func (s *Simulator) runDiagnostic(ctx context.Context, d requestedDiagnostic) {
	//nolint:gosec // simulated values, no need for cryptographic randomness
	rnd := rand.New(rand.NewSource(time.Now().UnixNano()))
	start := time.Now().UTC()

	var res diagnosticResult
	switch d.kind {
	case diagnosticPing:
		reps := s.intValue(d.object+".NumberOfRepetitions", 3)
		res = simulatePing(reps, Config.DiagnosticsPingRTT, rnd)
	case diagnosticDownload:
		url, _ := s.dm.GetValue(d.object + ".DownloadURL")
		res = simulateTransfer(d.kind, downloadSize(url.Value), Config.DiagnosticsDownloadMbps, start, rnd)
	case diagnosticUpload:
		size := s.intValue(d.object+".TestFileLength", defaultDownloadBytes)
		res = simulateTransfer(d.kind, int64(size), Config.DiagnosticsUploadMbps, start, rnd)
	}

	// Take about as long as the real test would, so the ACS sees the
	// Requested state for a while.
	time.Sleep(min(res.duration, maxDiagnosticDuration))

	for name, val := range res.values {
		s.dm.SetValue(d.object+"."+name, val)
	}
	for name, val := range res.optional {
		if _, ok := s.dm.GetValue(d.object + "." + name); ok {
			s.dm.SetValue(d.object+"."+name, val)
		}
	}
	s.logger.Info(ctx, "Diagnostics complete", log.F{"kind": d.kind.String(), "object": d.object})
}

func (s *Simulator) intValue(path string, def int) int {
	p, ok := s.dm.GetValue(path)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(p.Value))
	if err != nil || n <= 0 {
		return def
	}
	return n
}

type diagnosticResult struct {
	duration time.Duration
	// values are always written, optional ones only when the datamodel has
	// the parameter.
	values   map[string]string
	optional map[string]string
}

func simulatePing(reps int, rtt time.Duration, rnd *rand.Rand) diagnosticResult {
	if reps <= 0 {
		reps = 1
	}
	if rtt <= 0 {
		rtt = 12 * time.Millisecond
	}
	var sum, lo, hi time.Duration
	for i := range reps {
		d := jitter(rtt, rnd)
		sum += d
		if i == 0 || d < lo {
			lo = d
		}
		if d > hi {
			hi = d
		}
	}
	avg := sum / time.Duration(reps)
	ms := func(d time.Duration) string {
		return strconv.FormatInt(max(1, d.Round(time.Millisecond).Milliseconds()), 10)
	}
	us := func(d time.Duration) string { return strconv.FormatInt(d.Microseconds(), 10) }

	return diagnosticResult{
		// One echo per 200ms keeps a 3 repetitions ping well under a second.
		duration: time.Duration(reps) * 200 * time.Millisecond,
		values: map[string]string{
			diagnosticsStateParam: "Complete",
			"SuccessCount":        strconv.Itoa(reps),
			"FailureCount":        "0",
			"AverageResponseTime": ms(avg),
			"MinimumResponseTime": ms(lo),
			"MaximumResponseTime": ms(hi),
		},
		optional: map[string]string{
			"AverageResponseTimeDetailed": us(avg),
			"MinimumResponseTimeDetailed": us(lo),
			"MaximumResponseTimeDetailed": us(hi),
		},
	}
}

func simulateTransfer(kind diagnosticKind, size int64, mbps float64, start time.Time, rnd *rand.Rand) diagnosticResult {
	if size <= 0 {
		size = defaultDownloadBytes
	}
	if mbps <= 0 {
		mbps = 100
	}
	speed := mbps * (1 + diagnosticNoise*(2*rnd.Float64()-1)) * 1e6 // bit/s
	transfer := time.Duration(float64(size*8) / speed * float64(time.Second))
	wire := strconv.FormatInt(size+int64(math.Round(float64(size)*transferOverhead)), 10)

	tcpOpen := start
	tcpOpened := tcpOpen.Add(jitter(15*time.Millisecond, rnd))
	rom := tcpOpened.Add(time.Millisecond)
	bom := rom.Add(jitter(20*time.Millisecond, rnd))
	eom := bom.Add(transfer)
	ts := func(t time.Time) string { return t.UTC().Format(diagnosticTimeLayout) }

	res := diagnosticResult{
		duration: eom.Sub(start),
		values: map[string]string{
			// TR-143 uses "Completed" for the throughput tests.
			diagnosticsStateParam: "Completed",
			"ROMTime":             ts(rom),
			"BOMTime":             ts(bom),
			"EOMTime":             ts(eom),
		},
		optional: map[string]string{
			"TCPOpenRequestTime":  ts(tcpOpen),
			"TCPOpenResponseTime": ts(tcpOpened),
		},
	}
	sizeStr := strconv.FormatInt(size, 10)
	if kind == diagnosticDownload {
		res.values["TotalBytesReceived"] = wire
		res.optional["TestBytesReceived"] = sizeStr
	} else {
		res.values["TotalBytesSent"] = wire
		res.optional["TestBytesSent"] = sizeStr
	}
	return res
}

// downloadSize reads the file size from download URLs such as
// "http://host/downloads/20MB.file".
func downloadSize(url string) int64 {
	m := downloadSizeInURL.FindStringSubmatch(url)
	if m == nil {
		return defaultDownloadBytes
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n <= 0 {
		return defaultDownloadBytes
	}
	switch strings.ToUpper(m[2]) {
	case "KB":
		return n * 1000
	case "GB":
		return n * 1000 * 1000 * 1000
	default:
		return n * 1000 * 1000
	}
}

func jitter(d time.Duration, rnd *rand.Rand) time.Duration {
	return time.Duration(float64(d) * (1 + diagnosticNoise*(2*rnd.Float64()-1)))
}
