package route

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"soci-video-cdn/util"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	pongWait   = 60 * time.Second
	pingPeriod = (pongWait * 9) / 10
)

var (
	upgrader = websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
	}
)

// Encode accepts either a filename or url as a param
// If url is provided, it looks up the temp filename and connects to existing encoding if in progress
func Encode(w http.ResponseWriter, r *http.Request) {
	// Allow connections from anywhere
	if r.Method == "OPTIONS" {
		util.SendResponse(w, "", 200)
		return
	}
	upgrader.CheckOrigin = func(r *http.Request) bool {
		return true
	}

	// Upgrade the connection to a websocket
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		fmt.Println(err)
		if _, ok := err.(websocket.HandshakeError); !ok {
			fmt.Println(err)
		}
		return
	}
	defer ws.Close()

	// Get filename from either 'file' or 'url' parameter
	var filename string
	var baseFilename string
	
	if urlParam, ok := r.URL.Query()["url"]; ok && len(urlParam) > 0 && urlParam[0] != "" {
		// URL parameter provided - look up the temp filename
		postURL := urlParam[0]
		tempFilename, found := util.GetFilenameFromURL(postURL)
		if !found {
			ws.WriteMessage(websocket.TextMessage, []byte("Error: No encoding session found for this URL"))
			ws.Close()
			return
		}
		baseFilename = tempFilename
		filename = tempFilename + ".mp4"
		
		// Check if encoding is already in progress
		if session, exists := util.GetSession(baseFilename); exists {
			// Add this connection to the existing session
			session.AddConnection(ws)
			// Send current resolution if available
			if session.Resolution != "" {
				ws.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf("resolution:%v", session.Resolution)))
			}
			// Keep connection alive - progress updates will be broadcast from the encoding process
			// Wait for connection to close
			for {
				_, _, err := ws.ReadMessage()
				if err != nil {
					break
				}
			}
			return
		}
		// If no session exists but we have a URL, we can't start encoding without the temp file
		// This shouldn't happen, but handle it gracefully
		ws.WriteMessage(websocket.TextMessage, []byte("Error: Encoding not started for this URL"))
		ws.Close()
		return
	} else if fileParam, ok := r.URL.Query()["file"]; ok && len(fileParam) > 0 {
		// File parameter provided - use it directly
		filename = fileParam[0]
		baseFilename = strings.TrimSuffix(filename, filepath.Ext(filename))
	} else {
		ws.WriteMessage(websocket.TextMessage, []byte("Error: Must provide either 'file' or 'url' parameter"))
		ws.Close()
		return
	}

	// Check if encoding is already in progress for this file
	if session, exists := util.GetSession(baseFilename); exists {
		// Encoding already in progress - add this connection to the session
		session.AddConnection(ws)
		// Send current resolution if available
		if session.Resolution != "" {
			ws.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf("resolution:%v", session.Resolution)))
		}
		// Keep connection alive
		for {
			_, _, err := ws.ReadMessage()
			if err != nil {
				break
			}
		}
		return
	}

	// Start new encoding session
	session := util.GetOrCreateSession(baseFilename)
	session.AddConnection(ws)
	defer util.CloseSession(baseFilename)

	fmt.Printf("Encoding starting for %v\n", filename)
	inputPath := filepath.Join("files", "temp-videos", filename)
	probe, err := probeVideo(inputPath)
	if err != nil {
		fmt.Printf("Error probing %v: %v\n", filename, err)
		session.Broadcast([]byte("Error"))
		util.DeleteFilenameMapping(baseFilename)
		return
	}

	x := float64(probe.Width)
	y := float64(probe.Height)
	rotation := probe.Rotation
	nativeSize := math.Max(x, y)

	// Check and see if there's metadata for rotation. If so and it's 90deg or 270deg, swap the x and y resolution.
	if (rotation-90)%180 == 0 {
		x, y = y, x
	}

	resolutionMsg := fmt.Sprintf("resolution:%vx%v", x, y)
	session.Resolution = fmt.Sprintf("%vx%v", x, y)
	session.Broadcast([]byte(resolutionMsg))
	fmt.Printf("resolution:%vx%v\n", x, y)

	// For bitrates, we use 2 * the number of pixels
	// I.e. 8k has 33 million pixels, so we use 66Mbps
	nativeBitrate := "1M"
	var downscaleResolution string
	var elapsed int64

	// Halfway between 720p and 480p
	// ( 1280 + 854 ) / 2 == 1067
	if nativeSize > 1067 {
		nativeBitrate = "1.8M"
		if x > y {
			downscaleResolution = fmt.Sprintf("854x%0.f", math.RoundToEven(854*(y/x)/2)*2)
		} else {
			downscaleResolution = fmt.Sprintf("%0.fx854", math.RoundToEven(854*(x/y)/2)*2)
		}
		if elapsed, err = encodeToFormat(session, filename, "-480p", "0.8M", downscaleResolution, probe.Duration); err != nil {
			cleanupEncodedOutputs(baseFilename)
			util.DeleteFilenameMapping(baseFilename)
			return
		}
		fmt.Printf("480p finished: %vs\n", elapsed)
	}

	// Halfway between 1080p and 720p
	// ( 1920 + 1280 ) / 2 == 1600
	if nativeSize > 1600 {
		nativeBitrate = "4M"
		if x > y {
			downscaleResolution = fmt.Sprintf("1280x%0.f", math.RoundToEven(1280*(y/x)/2)*2)
		} else {
			downscaleResolution = fmt.Sprintf("%0.fx1280", math.RoundToEven(1280*(x/y)/2)*2)
		}
		if elapsed, err = encodeToFormat(session, filename, "-720p", "1.8M", downscaleResolution, probe.Duration); err != nil {
			cleanupEncodedOutputs(baseFilename)
			util.DeleteFilenameMapping(baseFilename)
			return
		}
		fmt.Printf("720p finished: %vs\n", elapsed)
	}

	// Halfway between 1440p and 1080p
	// ( 2560 + 1920 ) / 2 == 2240
	if nativeSize > 2240 {
		nativeBitrate = "7.2M"
		if x > y {
			downscaleResolution = fmt.Sprintf("1920x%0.f", math.RoundToEven(1920*(y/x)/2)*2)
		} else {
			downscaleResolution = fmt.Sprintf("%0.fx1920", math.RoundToEven(1920*(x/y)/2)*2)
		}
		if elapsed, err = encodeToFormat(session, filename, "-1080p", "4M", downscaleResolution, probe.Duration); err != nil {
			cleanupEncodedOutputs(baseFilename)
			util.DeleteFilenameMapping(baseFilename)
			return
		}
		fmt.Printf("1080p finished: %vs\n", elapsed)
	}

	// Halfway between 4k and 1440p
	// ( 3840 + 2560 ) / 2 == 3200
	if nativeSize > 3200 {
		nativeBitrate = "16.6M"
		if x > y {
			downscaleResolution = fmt.Sprintf("2560x%0.f", math.RoundToEven(2560*(y/x)/2)*2)
		} else {
			downscaleResolution = fmt.Sprintf("%0.fx2560", math.RoundToEven(2560*(x/y)/2)*2)
		}
		if elapsed, err = encodeToFormat(session, filename, "-1440p", "7.2M", downscaleResolution, probe.Duration); err != nil {
			cleanupEncodedOutputs(baseFilename)
			util.DeleteFilenameMapping(baseFilename)
			return
		}
		fmt.Printf("1440p finished: %vs\n", elapsed)
	}

	// Seriously what are they uploading that we need to downscale to 4k?
	// Halfway between 8k and 4k
	// ( 7680 + 3840 ) / 2 == 5760
	if nativeSize > 5760 {
		nativeBitrate = "66M"
		if x > y {
			downscaleResolution = fmt.Sprintf("3840x%0.f", math.RoundToEven(3840*(y/x)/2)*2)
		} else {
			downscaleResolution = fmt.Sprintf("%0.fx3840", math.RoundToEven(3840*(x/y)/2)*2)
		}
		if elapsed, err = encodeToFormat(session, filename, "-2160p", "16.6M", downscaleResolution, probe.Duration); err != nil {
			cleanupEncodedOutputs(baseFilename)
			util.DeleteFilenameMapping(baseFilename)
			return
		}
		fmt.Printf("4k finished: %vs\n", elapsed)
	}

	if elapsed, err = encodeToFormat(session, filename, "", nativeBitrate, fmt.Sprintf("%0.fx%0.f", x, y), probe.Duration); err != nil {
		cleanupEncodedOutputs(baseFilename)
		util.DeleteFilenameMapping(baseFilename)
		return
	}
	fmt.Printf("Source finished: %vs\n", elapsed)
	fmt.Printf("Encoding finished for %v\n", filename)

	// Check if we have a URL mapping for this filename (user submitted while encoding)
	if postURL, ok := util.GetURLFromFilename(baseFilename); ok {
		defer util.DeleteFilenameMapping(baseFilename)

		// Move the encoded files to the final URL
		if err := moveEncodedFiles(baseFilename, postURL); err != nil {
			fmt.Printf("Error moving encoded files: %v\n", err)
			session.Broadcast([]byte("Error"))
			return
		}
		fmt.Printf("Moved encoded files from %v to %v\n", baseFilename, postURL)

		// Notify backend that encoding is complete
		if err := util.NotifyEncodingComplete(postURL); err != nil {
			fmt.Printf("Error notifying backend of encoding completion: %v\n", err)
		} else {
			fmt.Printf("Notified backend that encoding is complete for %v\n", postURL)
		}
	}
}

type videoProbe struct {
	Width    int
	Height   int
	Rotation int
	Duration float64
}

func resolveBin(name string) string {
	localPath := filepath.Join("/usr/local/bin", name)
	if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
		return localPath
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return name
}

func probeVideo(inputPath string) (videoProbe, error) {
	cmd := exec.Command(
		resolveBin("ffprobe"),
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height,duration:stream_tags=rotate:stream_side_data=rotation:format=duration",
		"-of", "json",
		inputPath,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return videoProbe{}, fmt.Errorf("ffprobe failed: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}

	return parseFFprobeJSON(stdout.Bytes(), inputPath)
}

func parseFFprobeJSON(data []byte, inputPath string) (videoProbe, error) {
	var parsed struct {
		Streams []struct {
			Width    int    `json:"width"`
			Height   int    `json:"height"`
			Duration string `json:"duration"`
			Tags     struct {
				Rotate string `json:"rotate"`
			} `json:"tags"`
			SideDataList []struct {
				Rotation json.RawMessage `json:"rotation"`
			} `json:"side_data_list"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return videoProbe{}, fmt.Errorf("failed parsing ffprobe output: %w", err)
	}
	if len(parsed.Streams) == 0 {
		return videoProbe{}, fmt.Errorf("no video stream found in %s", inputPath)
	}

	stream := parsed.Streams[0]
	if stream.Width <= 0 || stream.Height <= 0 {
		return videoProbe{}, fmt.Errorf("invalid video dimensions %dx%d for %s", stream.Width, stream.Height, inputPath)
	}

	var rotation int
	foundRotation := false
	if stream.Tags.Rotate != "" {
		if v, err := strconv.ParseFloat(strings.TrimSpace(stream.Tags.Rotate), 64); err == nil {
			rotation = int(math.Round(v))
			foundRotation = true
		}
	}
	if !foundRotation {
		for _, sd := range stream.SideDataList {
			if r, ok := parseRotationValue(sd.Rotation); ok {
				rotation = r
				break
			}
		}
	}

	var duration float64
	if d, err := strconv.ParseFloat(strings.TrimSpace(parsed.Format.Duration), 64); err == nil && d > 0 {
		duration = d
	} else if d, err := strconv.ParseFloat(strings.TrimSpace(stream.Duration), 64); err == nil && d > 0 {
		duration = d
	}

	return videoProbe{
		Width:    stream.Width,
		Height:   stream.Height,
		Rotation: rotation,
		Duration: duration,
	}, nil
}

func parseRotationValue(raw json.RawMessage) (int, bool) {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if s == "" || s == "null" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return int(math.Round(v)), true
}

func buildFFmpegArgs(inputPath, outputPath, bitrate, size string) []string {
	return []string{
		"-hide_banner",
		"-y",
		"-i", inputPath,
		"-map", "0:v:0",
		"-map", "0:a:0?",
		"-c:v", "h264",
		"-b:v", bitrate,
		"-s", size,
		"-pix_fmt", "yuv420p",
		"-f", "mp4",
		"-progress", "pipe:1",
		"-nostats",
		outputPath,
	}
}

type tailBuffer struct {
	max int
	buf []byte
}

func (tb *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if tb.max <= 0 {
		return n, nil
	}
	if len(p) >= tb.max {
		tb.buf = append(tb.buf[:0], p[len(p)-tb.max:]...)
		return n, nil
	}
	tb.buf = append(tb.buf, p...)
	if len(tb.buf) > tb.max {
		tb.buf = append(tb.buf[:0], tb.buf[len(tb.buf)-tb.max:]...)
	}
	return n, nil
}

func (tb *tailBuffer) String() string {
	return string(tb.buf)
}

func parseClockDuration(val string) (float64, bool) {
	parts := strings.Split(val, ":")
	if len(parts) != 3 {
		return 0, false
	}
	h, err1 := strconv.ParseFloat(parts[0], 64)
	m, err2 := strconv.ParseFloat(parts[1], 64)
	s, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, false
	}
	return h*3600 + m*60 + s, true
}

func parseFFmpegProgress(r io.Reader, durationSec float64, onProgress func(float64)) {
	scanner := bufio.NewScanner(r)
	var outTimeSec float64
	hasOutTime := false

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		switch key {
		case "out_time_us":
			if us, err := strconv.ParseInt(val, 10, 64); err == nil && us >= 0 {
				outTimeSec = float64(us) / 1e6
				hasOutTime = true
			}
		case "out_time":
			if !hasOutTime {
				if sec, ok := parseClockDuration(val); ok && sec >= 0 {
					outTimeSec = sec
					hasOutTime = true
				}
			}
		case "progress":
			if val == "continue" && hasOutTime && durationSec > 0 && onProgress != nil {
				pct := (outTimeSec / durationSec) * 100
				if pct < 0 {
					pct = 0
				} else if pct > 100 {
					pct = 100
				}
				onProgress(pct)
			}
			hasOutTime = false
		}
	}
}

// EncodeToFormat encodes a video source and sends back progress via the websocket session
func EncodeToFormat(session *util.EncodingSession, filename string, suffix string, bitrate string, size string) (int64, error) {
	var duration float64
	if probe, err := probeVideo(filepath.Join("files", "temp-videos", filename)); err == nil {
		duration = probe.Duration
	}
	return encodeToFormat(session, filename, suffix, bitrate, size, duration)
}

func encodeToFormat(session *util.EncodingSession, filename string, suffix string, bitrate string, size string, durationSec float64) (int64, error) {
	start := time.Now().Unix()
	inputPath := filepath.Join("files", "temp-videos", filename)
	outputPath := filepath.Join("files", "videos", fmt.Sprintf("%v%v.mp4", strings.TrimSuffix(filename, filepath.Ext(filename)), suffix))

	label := "source"
	if len(suffix) > 0 {
		label = strings.TrimPrefix(suffix, "-")
	}

	args := buildFFmpegArgs(inputPath, outputPath, bitrate, size)
	cmd := exec.Command(resolveBin("ffmpeg"), args...)

	stderr := &tailBuffer{max: 64 * 1024}
	cmd.Stderr = stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Printf("ffmpeg stdout pipe error for %v (%v): %v\n", filename, label, err)
		if session != nil {
			session.Broadcast([]byte("Error"))
		}
		return 0, err
	}

	if err := cmd.Start(); err != nil {
		fmt.Printf("ffmpeg start error for %v (%v): %v\n", filename, label, err)
		if session != nil {
			session.Broadcast([]byte("Error"))
		}
		return 0, err
	}

	parseFFmpegProgress(stdout, durationSec, func(pct float64) {
		if session != nil {
			session.Broadcast([]byte(fmt.Sprintf("%v:%.1f", label, pct)))
		}
	})

	if err := cmd.Wait(); err != nil {
		_ = os.Remove(outputPath)
		fmt.Printf("ffmpeg failed for %v (%v): %v\n%s\n", filename, label, err, strings.TrimSpace(stderr.String()))
		if session != nil {
			session.Broadcast([]byte("Error"))
		}
		return 0, fmt.Errorf("ffmpeg failed for %v (%v): %w", filename, label, err)
	}

	info, err := os.Stat(outputPath)
	if err != nil || info.Size() == 0 {
		if err == nil {
			_ = os.Remove(outputPath)
			err = fmt.Errorf("ffmpeg produced empty output file %s", outputPath)
		} else {
			err = fmt.Errorf("ffmpeg produced no output file %s: %w", outputPath, err)
		}
		fmt.Printf("%v (%v)\n%s\n", err, label, strings.TrimSpace(stderr.String()))
		if session != nil {
			session.Broadcast([]byte("Error"))
		}
		return 0, err
	}

	if session != nil {
		session.Broadcast([]byte(fmt.Sprintf("%v:100", label)))
	}

	return time.Now().Unix() - start, nil
}

// moveEncodedFiles moves all encoded video files from temp filename to final URL.
// Returns an error if no non-empty encoded output files exist.
func moveEncodedFiles(tempFile, finalURL string) error {
	moved := 0

	// Move source file
	srcSource := filepath.Join("files", "videos", fmt.Sprintf("%v.mp4", tempFile))
	if info, err := os.Stat(srcSource); err == nil && info.Size() > 0 {
		dstSource := filepath.Join("files", "videos", fmt.Sprintf("%v.mp4", finalURL))
		if err := os.Rename(srcSource, dstSource); err != nil {
			return fmt.Errorf("error renaming source file: %v", err)
		}
		moved++
	}

	// Move resolution variants
	resolutions := []string{"2160p", "1440p", "1080p", "720p", "480p"}
	for _, res := range resolutions {
		srcPath := filepath.Join("files", "videos", fmt.Sprintf("%v-%v.mp4", tempFile, res))
		dstPath := filepath.Join("files", "videos", fmt.Sprintf("%v-%v.mp4", finalURL, res))
		if info, err := os.Stat(srcPath); err == nil && info.Size() > 0 {
			if err := os.Rename(srcPath, dstPath); err != nil {
				return fmt.Errorf("error renaming %v file: %v", res, err)
			}
			moved++
		}
	}

	if moved == 0 {
		return fmt.Errorf("no encoded output files found for %v", tempFile)
	}

	return nil
}

func cleanupEncodedOutputs(baseFilename string) {
	_ = os.Remove(filepath.Join("files", "videos", fmt.Sprintf("%v.mp4", baseFilename)))
	for _, res := range []string{"2160p", "1440p", "1080p", "720p", "480p"} {
		_ = os.Remove(filepath.Join("files", "videos", fmt.Sprintf("%v-%v.mp4", baseFilename, res)))
	}
}
