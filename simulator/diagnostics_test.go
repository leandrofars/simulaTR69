package simulator

import (
	"context"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/localhots/SimulaTR69/datamodel"
	"github.com/localhots/SimulaTR69/rpc"
)

func TestRequestedDiagnostics(t *testing.T) {
	params := []datamodel.Parameter{
		{Path: "Device.IP.Diagnostics.IPPing.Host", Value: "example.com"},
		{Path: "Device.IP.Diagnostics.IPPing.DiagnosticsState", Value: "Requested"},
		{Path: "InternetGatewayDevice.DownloadDiagnostics.DiagnosticsState", Value: "Requested"},
		{Path: "Device.UploadDiagnostics.DiagnosticsState", Value: "Requested"},
		{Path: "Device.IPPingDiagnostics.DiagnosticsState", Value: "None"},
		{Path: "Device.WiFi.NeighboringWiFiDiagnostic.DiagnosticsState", Value: "Requested"},
	}
	got := requestedDiagnostics(params)
	assert.Equal(t, []requestedDiagnostic{
		{kind: diagnosticPing, object: "Device.IP.Diagnostics.IPPing"},
		{kind: diagnosticDownload, object: "InternetGatewayDevice.DownloadDiagnostics"},
		{kind: diagnosticUpload, object: "Device.UploadDiagnostics"},
	}, got)
}

func TestDownloadSize(t *testing.T) {
	assert.EqualValues(t, 20_000_000, downloadSize("http://host/downloads/20MB.file"))
	assert.EqualValues(t, 200_000_000, downloadSize("http://host/downloads/200mb.bin"))
	assert.EqualValues(t, 512_000, downloadSize("http://host/512KB"))
	assert.EqualValues(t, defaultDownloadBytes, downloadSize("http://host/file"))
	assert.EqualValues(t, defaultDownloadBytes, downloadSize(""))
}

func TestSimulatePing(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	res := simulatePing(4, 10*time.Millisecond, rnd)
	v := res.values
	assert.Equal(t, "Complete", v["DiagnosticsState"])
	assert.Equal(t, "4", v["SuccessCount"])
	assert.Equal(t, "0", v["FailureCount"])

	minRTT, _ := strconv.Atoi(v["MinimumResponseTime"])
	avgRTT, _ := strconv.Atoi(v["AverageResponseTime"])
	maxRTT, _ := strconv.Atoi(v["MaximumResponseTime"])
	assert.LessOrEqual(t, minRTT, avgRTT)
	assert.LessOrEqual(t, avgRTT, maxRTT)
	assert.InDelta(t, 10, avgRTT, 2)
	assert.Contains(t, res.optional, "AverageResponseTimeDetailed")
}

func TestSimulateTransfer(t *testing.T) {
	start := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	rnd := rand.New(rand.NewSource(1))

	res := simulateTransfer(diagnosticDownload, 20_000_000, 400, start, rnd)
	v := res.values
	assert.Equal(t, "Completed", v["DiagnosticsState"])
	assert.Equal(t, "20400000", v["TotalBytesReceived"])
	assert.Equal(t, "20000000", res.optional["TestBytesReceived"])
	assert.NotContains(t, v, "TotalBytesSent")

	bom, err := time.Parse(time.RFC3339, v["BOMTime"])
	require.NoError(t, err)
	eom, err := time.Parse(time.RFC3339, v["EOMTime"])
	require.NoError(t, err)
	rom, err := time.Parse(time.RFC3339, v["ROMTime"])
	require.NoError(t, err)
	assert.True(t, rom.Before(bom))
	assert.True(t, bom.Before(eom))

	// 20 MB at 400 Mbit/s +-15%: 0.35s to 0.47s on the wire.
	mbps := float64(20_000_000*8) / eom.Sub(bom).Seconds() / 1e6
	assert.InDelta(t, 400, mbps, 400*diagnosticNoise+1)

	up := simulateTransfer(diagnosticUpload, 5_000_000, 100, start, rnd)
	assert.Equal(t, "5100000", up.values["TotalBytesSent"])
	assert.NotContains(t, up.values, "TotalBytesReceived")
}

const diagnosticsDataModel = `Parameter,Object,Writable,Value,Type
Device,true,true,,
Device.DeviceInfo.SerialNumber,false,false,SIM-0,xsd:string
Device.IP.Diagnostics.IPPing,true,true,,
Device.IP.Diagnostics.IPPing.DiagnosticsState,false,true,None,xsd:string
Device.IP.Diagnostics.IPPing.Host,false,true,,xsd:string
Device.IP.Diagnostics.IPPing.NumberOfRepetitions,false,true,3,xsd:unsignedInt
Device.IP.Diagnostics.IPPing.AverageResponseTimeDetailed,false,false,0,xsd:unsignedInt
Device.IP.Diagnostics.UploadDiagnostics,true,true,,
Device.IP.Diagnostics.UploadDiagnostics.DiagnosticsState,false,true,None,xsd:string
Device.IP.Diagnostics.UploadDiagnostics.UploadURL,false,true,,xsd:string
Device.IP.Diagnostics.UploadDiagnostics.TestFileLength,false,true,0,xsd:unsignedInt
`

func newDiagnosticsSimulator(t *testing.T) *Simulator {
	t.Helper()
	defaults, err := datamodel.LoadDataModel(strings.NewReader(diagnosticsDataModel))
	require.NoError(t, err)
	state, err := datamodel.LoadState("")
	require.NoError(t, err)
	return New(datamodel.New(state.WithDefaults(defaults)))
}

func setParameterValues(params map[string]string) *rpc.SetParameterValuesRequest {
	req := &rpc.SetParameterValuesRequest{}
	for name, val := range params {
		pv := rpc.ParameterValueDecoder{Name: name}
		pv.Value.Value = val
		pv.Value.Type = "xsd:string"
		req.ParameterList.ParameterValues = append(req.ParameterList.ParameterValues, pv)
	}
	return req
}

func TestSetParameterValuesRunsPing(t *testing.T) {
	s := newDiagnosticsSimulator(t)
	resp := s.handleSetParameterValues(context.Background(), "1", setParameterValues(map[string]string{
		"Device.IP.Diagnostics.IPPing.Host":             "8.8.8.8",
		"Device.IP.Diagnostics.IPPing.DiagnosticsState": "Requested",
	}))
	require.NotNil(t, resp.Body.SetParameterValuesResponse)

	// Nothing runs during the session.
	state, _ := s.dm.GetValue("Device.IP.Diagnostics.IPPing.DiagnosticsState")
	assert.Equal(t, "Requested", state.Value)

	s.processTasks()

	state, _ = s.dm.GetValue("Device.IP.Diagnostics.IPPing.DiagnosticsState")
	assert.Equal(t, "Complete", state.Value)
	success, _ := s.dm.GetValue("Device.IP.Diagnostics.IPPing.SuccessCount")
	assert.Equal(t, "3", success.Value)
	detailed, _ := s.dm.GetValue("Device.IP.Diagnostics.IPPing.AverageResponseTimeDetailed")
	assert.NotEqual(t, "0", detailed.Value)
	_, ok := s.dm.GetValue("Device.IP.Diagnostics.IPPing.MinimumResponseTimeDetailed")
	assert.False(t, ok, "optional parameters missing from the datamodel are not created")

	select {
	case evt := <-s.pendingEvents:
		assert.Equal(t, rpc.EventDiagnosticsComplete, evt)
	default:
		t.Fatal("expected a DIAGNOSTICS COMPLETE event")
	}
}

func TestSetParameterValuesRunsUpload(t *testing.T) {
	Config.DiagnosticsUploadMbps = 800
	s := newDiagnosticsSimulator(t)
	s.handleSetParameterValues(context.Background(), "1", setParameterValues(map[string]string{
		"Device.IP.Diagnostics.UploadDiagnostics.UploadURL":        "http://host/uploads",
		"Device.IP.Diagnostics.UploadDiagnostics.TestFileLength":   "1000000",
		"Device.IP.Diagnostics.UploadDiagnostics.DiagnosticsState": "Requested",
	}))
	s.processTasks()

	state, _ := s.dm.GetValue("Device.IP.Diagnostics.UploadDiagnostics.DiagnosticsState")
	assert.Equal(t, "Completed", state.Value)
	sent, _ := s.dm.GetValue("Device.IP.Diagnostics.UploadDiagnostics.TotalBytesSent")
	assert.Equal(t, "1020000", sent.Value)
	assert.Equal(t, rpc.EventDiagnosticsComplete, <-s.pendingEvents)
}

func TestSetParameterValuesWithoutDiagnostics(t *testing.T) {
	s := newDiagnosticsSimulator(t)
	s.handleSetParameterValues(context.Background(), "1", setParameterValues(map[string]string{
		"Device.IP.Diagnostics.IPPing.Host": "8.8.8.8",
	}))
	s.processTasks()
	assert.Empty(t, s.pendingEvents)
}
