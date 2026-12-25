package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// audioKbps is what a video variant's bitrate allows for the audio played beside it.
const audioKbps = 160

// writeMaster writes a film's master playlist, index.m3u8, from what's in its directory: every
// audio track, the original video and, once it's made, the 480p rung. It reports whether the
// file changed, and writes it atomically so a player never reads half of it.
//
// ffmpeg can write a master playlist itself (-master_pl_name), but it takes the video's
// bitrate from the source, and most MKVs don't state one. ffmpeg 6.1 (the VM's) then leaves
// the video out when the audio is copied, so players see audio only until the rung is added
// and only 480p after that; and when the audio is converted it lists the video at the audio's
// bitrate, so players take the original for the lightest quality.
//
// sourceKbps is the source's overall bitrate, or the cap when the video is re-encoded (0 if
// unknown). It's used while the film is still arriving, when the first few segments may not
// be typical; a complete film's numbers are measured.
func writeMaster(ctx context.Context, dir string, sourceKbps float64) (changed bool, err error) {
	b, err := os.ReadFile(filepath.Join(dir, "tracks.json"))
	if err != nil {
		return false, err
	}
	var tf trackFile
	if err := json.Unmarshal(b, &tf); err != nil {
		return false, fmt.Errorf("tracks.json: %w", err)
	}

	var m strings.Builder
	m.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	for i, a := range tf.Audio {
		uri := fmt.Sprintf("stream_a%d.m3u8", i)
		if _, err := os.Stat(filepath.Join(dir, uri)); err != nil {
			return false, err // still being prepared: nothing of this track to play yet
		}
		def, lang := "NO", ""
		if a.Default {
			def = "YES"
		}
		if a.Lang != "" {
			lang = fmt.Sprintf(`,LANGUAGE="%s"`, a.Lang)
		}
		fmt.Fprintf(&m, `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="group_aud",NAME="audio_%d",DEFAULT=%s%s,URI="%s"`+"\n", i+1, def, lang, uri)
	}
	if err := addVariant(ctx, &m, dir, "v", len(tf.Audio) > 0, sourceKbps); err != nil {
		return false, err
	}
	if _, done, err := readPlaylist(filepath.Join(dir, "stream_l.m3u8")); err == nil && done {
		if err := addVariant(ctx, &m, dir, "l", len(tf.Audio) > 0, 0); err != nil {
			return false, err
		}
	}

	master := filepath.Join(dir, "index.m3u8")
	if old, err := os.ReadFile(master); err == nil && string(old) == m.String() {
		return false, nil
	}
	tmp := master + ".tmp"
	if err := os.WriteFile(tmp, []byte(m.String()), 0o644); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, master)
}

// addVariant lists one video quality: "v" (the original) or "l" (the 480p rung).
func addVariant(ctx context.Context, m *strings.Builder, dir, name string, audio bool, sourceKbps float64) error {
	uri := "stream_" + name + ".m3u8"
	segs, done, err := readPlaylist(filepath.Join(dir, uri))
	if err != nil {
		return err
	}
	avg, peak := bitrates(dir, "seg_"+name+"_", segs)
	if !done {
		avg = math.Max(avg, sourceKbps)
		peak = math.Max(avg, peak)
	}
	if avg <= 0 {
		return fmt.Errorf("%s has no segments yet", uri)
	}
	initFile := filepath.Join(dir, "init_"+name+".mp4")
	w, h, err := videoSize(ctx, initFile)
	if err != nil {
		return err
	}
	codecs, err := avcCodec(initFile)
	if err != nil {
		return err
	}
	group := ""
	if audio {
		codecs += ",mp4a.40.2" // every track is AAC: see outputArgs
		group = `,AUDIO="group_aud"`
		avg, peak = avg+audioKbps, peak+audioKbps
	}
	fmt.Fprintf(m, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,RESOLUTION=%dx%d,CODECS=\"%s\"%s\n%s\n",
		int(peak*1000), int(avg*1000), w, h, codecs, group, uri)
	return nil
}

// bitrates measures a playlist's segments on disk: the average, and the highest single
// segment's, which is what HLS's BANDWIDTH should reflect.
func bitrates(dir, prefix string, durs []float64) (avg, peak float64) {
	var bits, secs float64
	for i, d := range durs {
		info, err := os.Stat(filepath.Join(dir, fmt.Sprintf("%s%05d.m4s", prefix, i)))
		if err != nil || d <= 0 {
			continue
		}
		b := float64(info.Size()) * 8 / 1000
		bits, secs, peak = bits+b, secs+d, math.Max(peak, b/d)
	}
	if secs == 0 {
		return 0, 0
	}
	return bits / secs, peak
}

// avcCodec is the RFC 6381 codec string (avc1.PPCCLL) players use to check they can decode a
// variant before picking it. It's the three bytes after the version in the init segment's
// avcC box: profile, compatibility flags and level.
func avcCodec(initFile string) (string, error) {
	b, err := os.ReadFile(initFile)
	if err != nil {
		return "", err
	}
	i := bytes.Index(b, []byte("avcC"))
	if i < 0 || len(b) < i+8 {
		return "", errors.New(filepath.Base(initFile) + " has no H.264 configuration")
	}
	return fmt.Sprintf("avc1.%02x%02x%02x", b[i+5], b[i+6], b[i+7]), nil
}

// repairMasters rewrites the master playlists of ready films that were prepared when ffmpeg
// wrote them (see writeMaster). It changes nothing for films that are fine.
func (s *Service) repairMasters(ctx context.Context) {
	list, err := s.Store.ReadyMedia(ctx)
	if err != nil {
		s.Log.Error("list ready films", "err", err)
		return
	}
	for _, m := range list {
		dir := s.hlsDir(m.ID)
		if _, err := os.Stat(filepath.Join(dir, "stream_v.m3u8")); err != nil {
			continue // the old single-playlist layout has no master
		}
		if changed, err := writeMaster(ctx, dir, 0); err != nil {
			s.Log.Warn("master playlist", "media", m.ID, "title", m.Title, "err", err)
		} else if changed {
			s.Log.Info("master playlist rewritten", "media", m.ID, "title", m.Title)
		}
	}
}
