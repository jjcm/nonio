package route

import (
	"bytes"
	"encoding/json"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"soci-video-cdn/config"
	"soci-video-cdn/util"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

func TestBuildFFmpegArgs(t *testing.T) {
	args := buildFFmpegArgs("files/temp-videos/video-1.mp4", "files/videos/video-1-480p.mp4", "0.8M", "480x854")

	assertFlagPair := func(flag, want string) {
		t.Helper()
		for i := 0; i < len(args)-1; i++ {
			if args[i] == flag && args[i+1] == want {
				return
			}
		}
		t.Errorf("expected flag pair %q %q in args %v", flag, want, args)
	}

	assertFlagPair("-i", "files/temp-videos/video-1.mp4")
	assertFlagPair("-map", "0:v:0")
	assertFlagPair("-map", "0:a:0?")
	assertFlagPair("-c:v", "h264")
	assertFlagPair("-b:v", "0.8M")
	assertFlagPair("-s", "480x854")
	assertFlagPair("-pix_fmt", "yuv420p")
	assertFlagPair("-f", "mp4")
	assertFlagPair("-progress", "pipe:1")

	if args[len(args)-1] != "files/videos/video-1-480p.mp4" {
		t.Errorf("expected output path as final arg, got %q", args[len(args)-1])
	}
}

func TestParseFFmpegProgress(t *testing.T) {
	sample := strings.Join([]string{
		"frame=0",
		"out_time_us=N/A",
		"progress=continue",
		"frame=5",
		"out_time_us=-100000",
		"progress=continue",
		"frame=15",
		"out_time_us=500000",
		"progress=continue",
		"frame=25",
		"out_time=00:00:01.500000",
		"progress=continue",
		"frame=30",
		"out_time_us=2500000",
		"progress=continue",
		"frame=30",
		"out_time_us=2000000",
		"progress=end",
	}, "\n")

	var got []float64
	parseFFmpegProgress(strings.NewReader(sample), 2.0, func(pct float64) {
		got = append(got, pct)
	})

	want := []float64{25, 75, 100}
	if len(got) != len(want) {
		t.Fatalf("got progress updates %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("progress[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestTailBuffer(t *testing.T) {
	tb := &tailBuffer{max: 8}
	_, _ = tb.Write([]byte("01234"))
	_, _ = tb.Write([]byte("56789abc"))
	if got := tb.String(); got != "56789abc" {
		t.Errorf("got %q, want %q", got, "56789abc")
	}
	_, _ = tb.Write([]byte("def"))
	if got := tb.String(); got != "89abcdef" {
		t.Errorf("got %q, want %q", got, "89abcdef")
	}
}

func TestParseFFprobeJSON(t *testing.T) {
	// Multiple side_data entries (e.g. Dolby Vision + Display Matrix -90) and stream duration fallback
	multiSideData := []byte(`{
		"streams": [{
			"width": 3840,
			"height": 2160,
			"duration": "12.500000",
			"tags": {},
			"side_data_list": [
				{"side_data_type": "DOVI configuration record"},
				{"side_data_type": "Display Matrix", "rotation": -90}
			]
		}],
		"format": {"duration": "N/A"}
	}`)
	p, err := parseFFprobeJSON(multiSideData, "iphone.mp4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Width != 3840 || p.Height != 2160 || p.Rotation != -90 || p.Duration != 12.5 {
		t.Errorf("got %+v, want 3840x2160 rot=-90 dur=12.5", p)
	}

	// Legacy stream_tags=rotate takes precedence
	tagRotate := []byte(`{
		"streams": [{
			"width": 1920,
			"height": 1080,
			"tags": {"rotate": "90"},
			"side_data_list": []
		}],
		"format": {"duration": "4.0"}
	}`)
	p, err = parseFFprobeJSON(tagRotate, "legacy.mp4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Rotation != 90 || p.Duration != 4.0 {
		t.Errorf("got %+v, want rot=90 dur=4.0", p)
	}

	// No video stream returns an error
	if _, err := parseFFprobeJSON([]byte(`{"streams": []}`), "audio-only.mp4"); err == nil {
		t.Errorf("expected error when no video stream is present")
	}
}

func withTempWorkDir(t *testing.T) string {
	t.Helper()
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir, err := ioutil.TempDir("", "video-cdn-test-*")
	if err != nil {
		t.Fatalf("tempdir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "files", "temp-videos"), 0755); err != nil {
		t.Fatalf("mkdir temp-videos: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "files", "videos"), 0755); err != nil {
		t.Fatalf("mkdir videos: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origDir)
		_ = os.RemoveAll(dir)
	})
	return dir
}

func TestMoveEncodedFilesRequiresNonEmptyOutput(t *testing.T) {
	withTempWorkDir(t)

	if err := moveEncodedFiles("missing", "final-post"); err == nil {
		t.Fatalf("expected error when no encoded files exist")
	}

	emptySrc := filepath.Join("files", "videos", "empty.mp4")
	if err := ioutil.WriteFile(emptySrc, nil, 0644); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	if err := moveEncodedFiles("empty", "final-post"); err == nil {
		t.Fatalf("expected error when only empty files exist")
	}
	if _, err := os.Stat(filepath.Join("files", "videos", "final-post.mp4")); !os.IsNotExist(err) {
		t.Fatalf("empty output should not have been moved")
	}

	if err := ioutil.WriteFile(filepath.Join("files", "videos", "ok.mp4"), []byte("video"), 0644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	if err := ioutil.WriteFile(filepath.Join("files", "videos", "ok-480p.mp4"), []byte("480p"), 0644); err != nil {
		t.Fatalf("write 480p: %v", err)
	}
	if err := moveEncodedFiles("ok", "good-post"); err != nil {
		t.Fatalf("expected moveEncodedFiles to succeed, got %v", err)
	}
	for _, name := range []string{"good-post.mp4", "good-post-480p.mp4"} {
		info, err := os.Stat(filepath.Join("files", "videos", name))
		if err != nil || info.Size() == 0 {
			t.Errorf("expected moved non-empty file %s, err=%v", name, err)
		}
	}
}

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath(resolveBin("ffmpeg")); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := exec.LookPath(resolveBin("ffprobe")); err != nil {
		t.Skip("ffprobe not available")
	}
}

// makeRotatedAPACMP4 creates a 320x240 MP4 with display-matrix rotation -90,
// stream 1 = AAC audio, and stream 2 = 4-channel audio tagged "apac" with an
// undecodable sample entry (matching iPhone spatial audio uploads).
func makeRotatedAPACMP4(t *testing.T, destPath string) {
	t.Helper()
	tmpDir, err := ioutil.TempDir("", "apac-gen-*")
	if err != nil {
		t.Fatalf("tempdir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	rawPath := filepath.Join(tmpDir, "raw.mp4")
	rotPath := filepath.Join(tmpDir, "rot.mp4")

	cmd := exec.Command(
		resolveBin("ffmpeg"),
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=1:size=320x240:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-f", "lavfi", "-i", "aevalsrc=0|0|0|0:s=48000:d=1",
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac",
		rawPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate raw mp4: %v\n%s", err, string(out))
	}

	cmd = exec.Command(
		resolveBin("ffmpeg"),
		"-y", "-hide_banner", "-loglevel", "error",
		"-display_rotation", "-90", "-i", rawPath,
		"-map", "0", "-c", "copy",
		rotPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("apply rotation: %v\n%s", err, string(out))
	}

	data, err := ioutil.ReadFile(rotPath)
	if err != nil {
		t.Fatalf("read rot mp4: %v", err)
	}
	idx := bytes.LastIndex(data, []byte("mp4a"))
	if idx < 0 {
		t.Fatalf("could not locate second mp4a atom to patch as apac")
	}
	copy(data[idx:idx+4], []byte("apac"))
	if esdsIdx := bytes.Index(data[idx:], []byte("esds")); esdsIdx >= 0 {
		copy(data[idx+esdsIdx:idx+esdsIdx+4], []byte("xxxx"))
	}
	if err := ioutil.WriteFile(destPath, data, 0644); err != nil {
		t.Fatalf("write apac mp4: %v", err)
	}
}

func probeStreamTypes(t *testing.T, path string) []string {
	t.Helper()
	out, err := exec.Command(
		resolveBin("ffprobe"),
		"-v", "error",
		"-show_entries", "stream=codec_type,codec_name,width,height",
		"-of", "csv=p=0",
		path,
	).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			lines = append(lines, s)
		}
	}
	return lines
}

func TestProbeAndEncodeMultiStreamAPACAndRotation(t *testing.T) {
	requireFFmpeg(t)
	withTempWorkDir(t)

	filename := "iphone-apac.mp4"
	inputPath := filepath.Join("files", "temp-videos", filename)
	makeRotatedAPACMP4(t, inputPath)

	probe, err := probeVideo(inputPath)
	if err != nil {
		t.Fatalf("probeVideo failed: %v", err)
	}
	if probe.Width != 320 || probe.Height != 240 {
		t.Errorf("got dimensions %dx%d, want 320x240", probe.Width, probe.Height)
	}
	if probe.Rotation != -90 {
		t.Errorf("got rotation %d, want -90", probe.Rotation)
	}
	if probe.Duration <= 0 {
		t.Errorf("expected positive duration, got %v", probe.Duration)
	}

	// Verify full WebSocket /encode flow moves the encoded file and notifies backend
	var notified int32
	var notifiedURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/post/encoding-complete" {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			notifiedURL = body["url"]
			atomic.AddInt32(&notified, 1)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer backend.Close()

	origAPIHost := config.Settings.APIHost
	config.Settings.APIHost = backend.URL
	defer func() { config.Settings.APIHost = origAPIHost }()

	util.SetFilenameToURL("iphone-apac", "pushups-fixed")
	defer util.DeleteFilenameMapping("iphone-apac")

	wsSrv := httptest.NewServer(http.HandlerFunc(Encode))
	defer wsSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/encode?file=" + filename
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()

	var messages []string
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}
		messages = append(messages, string(msg))
	}

	sawResolution := false
	sawSource100 := false
	for _, m := range messages {
		if m == "Error" {
			t.Fatalf("unexpected Error broadcast; messages=%v", messages)
		}
		if m == "resolution:240x320" {
			sawResolution = true
		}
		if m == "source:100" {
			sawSource100 = true
		}
	}
	if !sawResolution {
		t.Errorf("expected swapped resolution:240x320 broadcast, got %v", messages)
	}
	if !sawSource100 {
		t.Errorf("expected source:100 broadcast, got %v", messages)
	}

	outPath := filepath.Join("files", "videos", "pushups-fixed.mp4")
	info, err := os.Stat(outPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty moved output %s, err=%v", outPath, err)
	}

	streams := probeStreamTypes(t, outPath)
	if len(streams) != 2 {
		t.Fatalf("expected 2 output streams (1 video + 1 audio), got %v", streams)
	}
	if !strings.HasPrefix(streams[0], "h264,video,240,320") {
		t.Errorf("unexpected output video stream: %q", streams[0])
	}
	if !strings.HasPrefix(streams[1], "aac,audio") {
		t.Errorf("unexpected output audio stream: %q", streams[1])
	}
	if atomic.LoadInt32(&notified) != 1 || notifiedURL != "pushups-fixed" {
		t.Errorf("expected backend notified once for pushups-fixed, got count=%d url=%q", notified, notifiedURL)
	}
}

func TestEncodeVideoWithoutAudio(t *testing.T) {
	requireFFmpeg(t)
	withTempWorkDir(t)

	filename := "silent.mp4"
	inputPath := filepath.Join("files", "temp-videos", filename)
	cmd := exec.Command(
		resolveBin("ffmpeg"),
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=1:size=320x240:rate=10",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		inputPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate silent mp4: %v\n%s", err, string(out))
	}

	if _, err := EncodeToFormat(nil, filename, "", "1M", "320x240"); err != nil {
		t.Fatalf("EncodeToFormat failed on video without audio: %v", err)
	}

	outPath := filepath.Join("files", "videos", "silent.mp4")
	info, err := os.Stat(outPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty output %s, err=%v", outPath, err)
	}
	streams := probeStreamTypes(t, outPath)
	if len(streams) != 1 || !strings.HasPrefix(streams[0], "h264,video,320,240") {
		t.Errorf("expected 1 video stream, got %v", streams)
	}
}

func TestEncodeFailureBroadcastsErrorAndSkipsBackendNotify(t *testing.T) {
	requireFFmpeg(t)
	withTempWorkDir(t)

	// Create a valid 321x241 yuv444p mp4: ffprobe succeeds, but ffmpeg encoding
	// to -pix_fmt yuv420p at 321x241 fails because yuv420p requires even dimensions.
	filename := "odd-dims.mp4"
	inputPath := filepath.Join("files", "temp-videos", filename)
	cmd := exec.Command(
		resolveBin("ffmpeg"),
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=1:size=321x241:rate=10",
		"-c:v", "libx264", "-pix_fmt", "yuv444p",
		inputPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate odd-dims mp4: %v\n%s", err, string(out))
	}

	var notified int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/post/encoding-complete" {
			atomic.AddInt32(&notified, 1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	origAPIHost := config.Settings.APIHost
	config.Settings.APIHost = backend.URL
	defer func() { config.Settings.APIHost = origAPIHost }()

	util.SetFilenameToURL("odd-dims", "broken-post")
	defer util.DeleteFilenameMapping("odd-dims")

	wsSrv := httptest.NewServer(http.HandlerFunc(Encode))
	defer wsSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/encode?file=" + filename
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()

	var messages []string
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}
		messages = append(messages, string(msg))
	}

	sawError := false
	for _, m := range messages {
		if m == "Error" {
			sawError = true
		}
		if m == "source:100" {
			t.Errorf("should not broadcast source:100 on ffmpeg failure; messages=%v", messages)
		}
	}
	if !sawError {
		t.Errorf("expected Error broadcast on ffmpeg failure, got %v", messages)
	}
	if atomic.LoadInt32(&notified) != 0 {
		t.Errorf("backend should NOT be notified on failed encode, got %d calls", notified)
	}
	if _, err := os.Stat(filepath.Join("files", "videos", "odd-dims.mp4")); !os.IsNotExist(err) {
		t.Errorf("expected failed output file to be cleaned up")
	}
	if _, err := os.Stat(filepath.Join("files", "videos", "broken-post.mp4")); !os.IsNotExist(err) {
		t.Errorf("expected no moved output file on failed encode")
	}
}
