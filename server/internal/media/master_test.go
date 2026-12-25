package media

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"anda/internal/store"
)

func needFFmpeg(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
}

// makeMKV makes a 720p film of about 2.5 Mbit/s in a container that, like most MKVs, doesn't
// state its video's bitrate.
func makeMKV(t *testing.T, path, audioCodec string, seconds, gop int) {
	t.Helper()
	d, g := strconv.Itoa(seconds), strconv.Itoa(gop)
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24:duration="+d,
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+d,
		"-vf", "noise=alls=30:allf=t", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "2500k", "-maxrate", "2500k", "-bufsize", "2500k",
		"-g", g, "-keyint_min", g, "-sc_threshold", "0", "-pix_fmt", "yuv420p", "-c:a", audioCodec, "-shortest", path).CombinedOutput(); err != nil {
		t.Fatalf("make film: %v %s", err, out)
	}
}

var originalLine = regexp.MustCompile(`(?m)^#EXT-X-STREAM-INF:BANDWIDTH=(\d+),AVERAGE-BANDWIDTH=(\d+),RESOLUTION=1280x720,CODECS="avc1\.[0-9a-f]{6},mp4a\.40\.2",AUDIO="group_aud"\nstream_v\.m3u8$`)

// checkOriginal fails unless the master lists the original video once, with its audio, at
// something near its real bitrate.
func checkOriginal(t *testing.T, master string) {
	t.Helper()
	m := originalLine.FindStringSubmatch(master)
	if m == nil || strings.Count(master, "stream_v.m3u8") != 1 {
		t.Fatalf("original video not listed properly:\n%s", master)
	}
	peak, _ := strconv.Atoi(m[1])
	avg, _ := strconv.Atoi(m[2])
	if avg < 1_800_000 || avg > 4_500_000 || peak < avg {
		t.Fatalf("original listed at %d (average %d) bit/s, want about 2.7 Mbit/s", peak, avg)
	}
}

func TestMasterPlaylist(t *testing.T) {
	needFFmpeg(t)
	t.Parallel()
	for _, audio := range []string{"aac", "ac3"} { // copied, and converted
		t.Run(audio, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			src := filepath.Join(dir, "film.mkv")
			makeMKV(t, src, audio, 12, 48)
			p, err := runProbe(context.Background(), src)
			if err != nil || p.Kbps < 1800 {
				t.Fatalf("probe: %.0f kbit/s, %v", p.Kbps, err)
			}
			s := &Service{HLSDir: dir, LowRung: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			film := s.hlsDir(1)
			if err := remux(context.Background(), src, film, p, false); err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(film, "index.m3u8")
			good, _ := os.ReadFile(index)
			checkOriginal(t, string(good))

			// What ffmpeg 6.1 left on the VM, for copied and converted audio, plus the rung as
			// it was added to the first: no original at all, and a rung without its audio.
			const media = "#EXTM3U\n#EXT-X-VERSION:7\n" + `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="group_aud",NAME="audio_1",DEFAULT=YES,URI="stream_a0.m3u8"` + "\n"
			for name, broken := range map[string]string{
				"no video":      media,
				"audio bitrate": media + `#EXT-X-STREAM-INF:BANDWIDTH=176000,RESOLUTION=1280x720,CODECS="avc1.640028,mp4a.40.2",AUDIO="group_aud"` + "\nstream_v.m3u8\n\n",
				"rung only":     media + `#EXT-X-STREAM-INF:BANDWIDTH=256423,AVERAGE-BANDWIDTH=249776,RESOLUTION=854x480,CODECS="avc1.64001e"` + "\nstream_l.m3u8\n",
			} {
				os.WriteFile(index, []byte(broken), 0o644)
				s.Store = readyFilms{list: []store.Media{{ID: 1}, {ID: 2}}} // 2 has no files: skipped
				s.repairMasters(context.Background())
				if got, _ := os.ReadFile(index); string(got) != string(good) {
					t.Fatalf("%s: not repaired:\n%s", name, got)
				}
			}
			if changed, err := writeMaster(context.Background(), film, 0); changed || err != nil {
				t.Fatalf("a good playlist was rewritten (%v, %v)", changed, err)
			}

			// With the 480p rung made, both are listed, the rung as the lighter one.
			if err := s.makeRung(context.Background(), 1); err != nil {
				t.Fatal(err)
			}
			both, _ := os.ReadFile(index)
			checkOriginal(t, string(both))
			low := regexp.MustCompile(`BANDWIDTH=(\d+),AVERAGE-BANDWIDTH=\d+,RESOLUTION=854x480,CODECS="avc1\.[0-9a-f]{6},mp4a\.40\.2",AUDIO="group_aud"\nstream_l\.m3u8`).FindStringSubmatch(string(both))
			if low == nil {
				t.Fatalf("rung not listed with its audio:\n%s", both)
			}
			if lowBW, _ := strconv.Atoi(low[1]); lowBW > 1_600_000 {
				t.Fatalf("rung listed at %d bit/s", lowBW)
			}
		})
	}
}

// readyFilms is a store that only knows which films are ready.
type readyFilms struct {
	store.MediaStore
	list []store.Media
}

func (r readyFilms) ReadyMedia(context.Context) ([]store.Media, error) { return r.list, nil }

// While a film is still arriving, its master playlist lists the video as soon as there's
// something to play, and nothing is reported as prepared before that. Video being re-encoded
// is listed at its new bitrate, not the source's.
func TestMasterWhileArriving(t *testing.T) {
	needFFmpeg(t)
	t.Run("copied", func(t *testing.T) {
		t.Parallel()
		masterWhileArriving(t, false)
	})
	t.Run("re-encoded", func(t *testing.T) {
		t.Parallel()
		masterWhileArriving(t, true)
	})
}

func masterWhileArriving(t *testing.T, transcode bool) {
	dir := t.TempDir()
	src := filepath.Join(dir, "film.mkv")
	makeMKV(t, src, "aac", 24, 48)
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	p, err := runProbe(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	check := checkOriginal
	if transcode {
		p.Kbps = 25_000 // as if it were a 4K film
		check = func(t *testing.T, master string) {
			t.Helper()
			v := regexp.MustCompile(`AVERAGE-BANDWIDTH=(\d+),RESOLUTION=\d+x\d+,CODECS="avc1\.[0-9a-f]{6},mp4a\.40\.2",AUDIO="group_aud"\nstream_v\.m3u8`).FindStringSubmatch(master)
			if v == nil {
				t.Fatalf("video not listed with its audio:\n%s", master)
			}
			if avg, _ := strconv.Atoi(v[1]); avg < 100_000 || avg > 2*transcodeKbps*1000 {
				t.Fatalf("re-encoded video listed at %d bit/s:\n%s", avg, master)
			}
		}
	}
	rest := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		// Half at once, then a trickle that stops short of the end until the test says so.
		// It has to keep moving: ffmpeg 6.1 reports no progress while its input is stalled.
		at := len(b) / 2
		w.Write(b[:at])
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			w.(http.Flusher).Flush()
			select {
			case <-rest:
				w.Write(b[at:])
				return
			case <-r.Context().Done():
				return
			case <-tick.C:
				if n := min(at+len(b)/600, len(b)*9/10); n > at {
					w.Write(b[at:n])
					at = n
				}
			}
		}
	}))
	defer srv.Close()

	s := &Service{HLSDir: dir, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	film := s.hlsDir(1)
	if err := os.MkdirAll(film, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeTracks(film, p); err != nil {
		t.Fatal(err)
	}
	job := &jobProgress{}
	s.jobs().running[1] = job
	prepared := func() float64 {
		j := s.jobs()
		j.mu.Lock()
		defer j.mu.Unlock()
		return job.preparedSeconds
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- s.remuxLive(ctx, 1, srv.URL+"/film.mkv", film, p, transcode) }()

	index := filepath.Join(film, "index.m3u8")
	for {
		sec := prepared()
		master, err := os.ReadFile(index)
		if err != nil && sec > 0 {
			t.Fatalf("%.1fs reported as prepared with no master playlist", sec)
		}
		if err == nil && sec > 6 {
			check(t, string(master))
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("finished before the rest arrived: %v", err)
		case <-ctx.Done():
			t.Fatal("no master playlist while the film was arriving")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if _, done, _ := readPlaylist(filepath.Join(film, "stream_v.m3u8")); done {
		t.Fatal("the film was already complete; this tests one still arriving")
	}
	close(rest)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	master, _ := os.ReadFile(index)
	check(t, string(master))
}

// Keyframes 7s apart leave the rung a 3s segment before each one. That's as short as it
// gets, so the rung is finished, not one to make again at every start.
func TestRungMadeOnce(t *testing.T) {
	needFFmpeg(t)
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "film.mkv")
	makeMKV(t, src, "aac", 21, 168)
	p, err := runProbe(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{HLSDir: dir, LowRung: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	film := s.hlsDir(1)
	if err := remux(context.Background(), src, film, p, false); err != nil {
		t.Fatal(err)
	}
	if err := s.makeRung(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(filepath.Join(film, "stream_l.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.makeRung(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(filepath.Join(film, "stream_l.m3u8")); !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("the rung was made again")
	}
}
