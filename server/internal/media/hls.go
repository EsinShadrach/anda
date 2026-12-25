package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"anda/internal/store"
)

// probe is what ffprobe says about a file: its first video stream, every audio and
// subtitle stream, and the duration.
type probe struct {
	VideoCodec     string
	Profile        string
	PixFmt         string
	Width          int
	Height         int
	ColorTransfer  string // e.g. smpte2084 (HDR10), arib-std-b67 (HLG)
	ColorPrimaries string // e.g. bt2020
	ColorSpace     string // e.g. bt2020nc
	AudioCodec     string // the first audio track's
	Audio          []streamInfo
	Subs           []streamInfo
	Duration       float64
	Kbps           float64 // the whole file's bitrate; 0 if unknown
}

// netProtocols limits ffmpeg to plain network reads for URL inputs, so a crafted source
// can't reach local files (file:, concat:, subfile:...) or other protocols.
const netProtocols = "http,https,tls,tcp"

func runProbe(ctx context.Context, path string) (probe, error) {
	args := []string{"-v", "error", "-print_format", "json", "-show_streams", "-show_format"}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		args = append(args, "-protocol_whitelist", netProtocols)
	}
	out, err := exec.CommandContext(ctx, "ffprobe", append(args, path)...).Output()
	if err != nil {
		return probe{}, fmt.Errorf("ffprobe: %w", err)
	}
	var raw struct {
		Streams []struct {
			CodecType      string                           `json:"codec_type"`
			CodecName      string                           `json:"codec_name"`
			Profile        string                           `json:"profile"`
			PixFmt         string                           `json:"pix_fmt"`
			Width          int                              `json:"width"`
			Height         int                              `json:"height"`
			ColorTransfer  string                           `json:"color_transfer"`
			ColorPrimaries string                           `json:"color_primaries"`
			ColorSpace     string                           `json:"color_space"`
			Tags           struct{ Language, Title string } `json:"tags"`
			Disposition    struct {
				Default, Forced, Comment int
			} `json:"disposition"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
			BitRate  string `json:"bit_rate"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return probe{}, fmt.Errorf("ffprobe output: %w", err)
	}
	var p probe
	for _, s := range raw.Streams {
		info := streamInfo{
			Codec: s.CodecName, Lang: NormLang(s.Tags.Language), Title: trackTitle(s.Tags.Title),
			Default: s.Disposition.Default == 1, Forced: s.Disposition.Forced == 1,
		}
		switch s.CodecType {
		case "video":
			if p.VideoCodec == "" {
				p.VideoCodec, p.Profile, p.PixFmt = s.CodecName, s.Profile, s.PixFmt
				p.Width, p.Height = s.Width, s.Height
				p.ColorTransfer, p.ColorPrimaries, p.ColorSpace = s.ColorTransfer, s.ColorPrimaries, s.ColorSpace
			}
		case "audio":
			if p.AudioCodec == "" {
				p.AudioCodec = s.CodecName
			}
			info.Index = len(p.Audio)
			p.Audio = append(p.Audio, info)
		case "subtitle":
			info.Index = len(p.Subs)
			p.Subs = append(p.Subs, info)
		}
	}
	p.Duration, _ = strconv.ParseFloat(raw.Format.Duration, 64)
	bps, _ := strconv.ParseFloat(raw.Format.BitRate, 64)
	p.Kbps = bps / 1000
	return p, nil
}

// compatible reports whether browsers can play the video as it is, so no video encoding
// is needed. Anything else (HEVC, AV1, VP9, 10-bit, HDR, etc.) is re-encoded to 8-bit
// H.264 on demand. Audio is handled separately: see outputArgs.
func compatible(p probe) (bool, string) {
	if p.VideoCodec != "h264" {
		return false, "video is " + orNone(p.VideoCodec) + ", browsers need H.264"
	}
	if strings.Contains(p.Profile, "10") || strings.Contains(p.Profile, "4:2:2") || strings.Contains(p.Profile, "4:4:4") {
		return false, "H.264 profile " + p.Profile + " isn't supported by browsers"
	}
	if p.PixFmt != "" && p.PixFmt != "yuv420p" && p.PixFmt != "yuvj420p" {
		return false, "pixel format " + p.PixFmt + " isn't supported by browsers"
	}
	return true, ""
}

func isHDR(p probe) bool {
	trc := strings.ToLower(p.ColorTransfer)
	prim := strings.ToLower(p.ColorPrimaries)
	return trc == "smpte2084" || trc == "arib-std-b67" || strings.HasPrefix(prim, "bt2020")
}

var (
	zscaleOnce sync.Once
	zscaleOK   bool
)

// hasZscale reports whether ffmpeg was built with both zscale and tonemap filters
// (needed for proper HDR-to-SDR tone mapping).
func hasZscale() bool {
	zscaleOnce.Do(func() {
		out, err := exec.Command("ffmpeg", "-hide_banner", "-filters").Output()
		if err != nil {
			return
		}
		s := string(out)
		zscaleOK = strings.Contains(s, " zscale ") && strings.Contains(s, " tonemap ")
	})
	return zscaleOK
}

// transcodeThreads caps ffmpeg threads so re-encoding stays inside the container's memory limit.
func transcodeThreads() string {
	return strconv.Itoa(min(max(runtime.NumCPU(), 1), 2))
}

// fitWidth scales (w, h) down so width <= maxW, rounding both dimensions to even integers.
func fitWidth(w, h, maxW int) (int, int) {
	if w <= 0 || h <= 0 || w <= maxW {
		return w, h
	}
	nw := maxW &^ 1
	nh := int(float64(h)*float64(nw)/float64(w)+0.5) &^ 1
	if nh < 2 {
		nh = 2
	}
	return nw, nh
}

// transcodeFilter builds the ffmpeg -vf graph, always downscaling to <=1280px BEFORE
// float32 HDR tone mapping (3840x1600 -> 1280x534 is ~9x fewer pixels and ~9x less RAM).
func transcodeFilter(p probe) string {
	nw, nh := fitWidth(p.Width, p.Height, 1280)
	if isHDR(p) && hasZscale() {
		if nw > 0 && nh > 0 && nw < p.Width {
			return fmt.Sprintf("zscale=w=%d:h=%d:t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p", nw, nh)
		}
		if p.Width == 0 {
			return `scale=trunc(min(1280\,iw)/2)*2:-2,zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p`
		}
		return "zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p"
	}
	if nw > 0 && nh > 0 && nw < p.Width {
		return fmt.Sprintf("scale=%d:%d,format=yuv420p", nw, nh)
	}
	if p.Width == 0 {
		return `scale=trunc(min(1280\,iw)/2)*2:-2,format=yuv420p`
	}
	return "format=yuv420p"
}

func orNone(s string) string {
	if s == "" {
		return "missing"
	}
	return s
}

// remux copies (or, when transcode is true, re-encodes) the streams into fMP4 HLS segments.
// It writes to a temp dir and swaps it in only when complete, so a player never sees half a film.
func remux(ctx context.Context, src, dst string, p probe, transcode bool) error {
	tmp := dst + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	if err := writeTracks(tmp, p); err != nil {
		return err
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if transcode {
		args = append(args, "-threads", transcodeThreads())
	}
	args = append(args, "-i", src)
	args = append(args, outputArgsWithVideo(p, "vod", transcode)...)
	name := "ffmpeg"
	// Low priority: shares the CPU with everything else on the VM.
	niceLevel := "10"
	if transcode {
		niceLevel = "19"
	}
	if nice, err := exec.LookPath("nice"); err == nil {
		name, args = nice, append([]string{"-n", niceLevel, "ffmpeg"}, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = tmp
	if out, err := cmd.CombinedOutput(); err != nil {
		os.RemoveAll(tmp)
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("ffmpeg: %w: %s", err, msg)
	}
	if _, err := writeMaster(ctx, tmp, p.Kbps); err != nil {
		os.RemoveAll(tmp)
		return fmt.Errorf("master playlist: %w", err)
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// prepare probes one film and remuxes (or re-encodes) it so browsers can play it.
func (s *Service) prepare(ctx context.Context, m store.Media) {
	log := s.Log.With("media", m.ID, "title", m.Title)
	if err := s.Store.SetHLSState(ctx, m.ID, store.HLSRemuxing, ""); err != nil {
		log.Error("set hls state", "err", err)
		return
	}
	fail := func(state string, err error) {
		log.Warn("hls not prepared", "state", state, "reason", err)
		if err := s.Store.SetHLSState(ctx, m.ID, state, err.Error()); err != nil {
			log.Error("set hls state", "err", err)
		}
	}

	src := filepath.Join(s.Dir, filepath.FromSlash(m.Path))
	pctx, cancel := context.WithTimeout(ctx, time.Minute)
	p, err := runProbe(pctx, src)
	cancel()
	if err != nil {
		fail(store.HLSFailed, err)
		return
	}
	if err := s.Store.SetProbe(ctx, m.ID, p.VideoCodec, p.AudioCodec, p.Duration); err != nil {
		log.Error("save probe", "err", err)
	}
	if p.VideoCodec == "" {
		fail(store.HLSIncompatible, errors.New("no video stream found"))
		return
	}
	ok, why := compatible(p)
	transcode := !ok
	if transcode {
		log.Info("re-encoding incompatible video", "reason", why, "hdr", isHDR(p), "size", fmt.Sprintf("%dx%d", p.Width, p.Height))
	}

	start := time.Now()
	timeout := 20 * time.Minute
	if transcode {
		timeout = time.Duration(p.Duration)*time.Second*6 + 30*time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	err = remux(rctx, src, s.hlsDir(m.ID), p, transcode)
	cancel()
	if err != nil {
		fail(store.HLSFailed, err)
		return
	}
	if err := s.Store.SetHLSState(ctx, m.ID, store.HLSReady, ""); err != nil {
		log.Error("set hls state", "err", err)
		return
	}
	log.Info("hls ready", "took", time.Since(start).Round(time.Millisecond), "duration", p.Duration, "transcoded", transcode)
	s.queueRung(m.ID)
}

func (s *Service) hlsDir(id int64) string {
	return filepath.Join(s.HLSDir, strconv.FormatInt(id, 10))
}
