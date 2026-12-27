//go:build !windows

package usecase

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func needsFFmpeg(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
}

func makeMedia(t *testing.T, path string, args ...string) {
	t.Helper()
	out, err := exec.Command("ffmpeg", append(append([]string{"-hide_banner", "-y"}, args...), path)...).CombinedOutput()
	require.NoError(t, err, string(out))
}

// A live playlist never ends: a player goes on asking for what comes next. It is
// refused for what it is, whatever the file says it is, and so is any other
// list that names more files or addresses to open.
func TestAPlaylistIsNeverOpened(t *testing.T) {
	needsFFmpeg(t)
	dir := t.TempDir()
	makeMedia(t, filepath.Join(dir, "seg.ts"), "-f", "lavfi", "-i", "testsrc=d=2:s=64x64", "-f", "lavfi", "-i", "sine=d=2", "-c:a", "mp2")
	for name, text := range map[string]string{
		"endless": "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg.ts\n",
		"dash":    `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"></MPD>`,
		"concat":  "ffconcat version 1.0\nfile seg.ts\n",
	} {
		in := filepath.Join(dir, name+".mp4")
		require.NoError(t, os.WriteFile(in, []byte(text), 0o600))
		start := time.Now()
		require.Error(t, takeVideoThumbnail(context.Background(), in, filepath.Join(dir, name+".png")), name)
		_, err := convertMedia(context.Background(), []string{"-i", in, "-y", filepath.Join(dir, name+"-out.mp4")})
		require.Error(t, err, name)
		_, err = voiceNote(context.Background(), in, filepath.Join(dir, name+".ogg"))
		require.Error(t, err, name)
		_, err = runFFProbe("-show_entries", "format=duration", in)
		require.Error(t, err, name)
		require.Less(t, time.Since(start), 5*time.Second, name)
	}
}

func TestOrdinaryMediaStillConverts(t *testing.T) {
	needsFFmpeg(t)
	dir, ctx := t.TempDir(), context.Background()
	picture := []string{"-f", "lavfi", "-i", "testsrc=d=2:s=320x240:r=10"}
	both := append(append([]string{}, picture...), "-f", "lavfi", "-i", "sine=d=2", "-shortest")
	for name, args := range map[string][]string{
		"a.mp4": append(both, "-pix_fmt", "yuv420p"), "a.mov": append(both, "-pix_fmt", "yuv420p"), "a.webm": append(both, "-c:v", "libvpx", "-c:a", "libopus"),
		"a.mkv": both, "a.avi": both, "a.gif": picture, "a.3gp": append(picture, "-c:v", "mpeg4"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := filepath.Join(dir, name)
			makeMedia(t, in, args...)
			require.NoError(t, takeVideoThumbnail(ctx, in, in+".png"))
			for _, hd := range []bool{false, true} {
				out := in + strconv.FormatBool(hd) + "-out.mp4"
				convert, ok := buildVideoTranscodeArgs(in, out, true, hd)
				require.True(t, ok)
				log, err := convertMedia(ctx, convert)
				require.NoError(t, err, log)
				meta := getVideoMetadata(out)
				require.InDelta(t, 2, meta.Seconds, 1)
			}
		})
	}
	sound := []string{"-f", "lavfi", "-i", "sine=d=3"}
	for name, args := range map[string][]string{
		"b.mp3": sound, "b.m4a": sound, "b.ogg": append(sound, "-c:a", "libopus"), "b.wav": sound, "b.flac": sound, "b.aac": sound,
		"b.webm": append(sound, "-c:a", "libopus"), "b.wma": sound,
		"b.caf": sound, "b.aiff": sound,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := filepath.Join(dir, name)
			makeMedia(t, in, args...)
			require.InDelta(t, 3, getAudioDuration(in), 1)
			require.NotEqual(t, generateDefaultWaveform(), generateWaveform(in))
			log, err := voiceNote(ctx, in, in+"-out.ogg")
			require.NoError(t, err, log)
			require.InDelta(t, 3, getAudioDuration(in+"-out.ogg"), 1)
		})
	}
	// Stickers: a picture becomes webp, and an animated webp is still read as one.
	png, webp, moving := filepath.Join(dir, "s.png"), filepath.Join(dir, "s.webp"), filepath.Join(dir, "m.webp")
	makeMedia(t, png, "-f", "lavfi", "-i", "testsrc=s=128x128", "-frames:v", "1")
	out, err := ffmpegCommand(ctx, stickerInputs, buildStickerWebPFFmpegArgs(png, webp)...).CombinedOutput()
	require.NoError(t, err, string(out))
	makeMedia(t, moving, "-f", "lavfi", "-i", "testsrc=d=1:s=128x128:r=5", "-c:v", "libwebp_anim", "-loop", "0")
	animated, w, h := getWebPInfo(ctx, moving)
	require.Equal(t, []any{true, 128, 128}, []any{animated, w, h})
}

// A tool that hangs is stopped, and so is whatever it started.
func TestAHangingToolIsKilledWithItsChildren(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(dir, "child")
	fake := "#!/bin/sh\nsleep 60 &\necho $! >> " + pid + "\nwait\n"
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, tool), []byte(fake), 0o755))
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	saved := []time.Duration{mediaReadWait, mediaConvertWait}
	mediaReadWait, mediaConvertWait = 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { mediaReadWait, mediaConvertWait = saved[0], saved[1] })
	start := time.Now()
	require.Error(t, takeVideoThumbnail(context.Background(), "in", "out"))
	_, err := convertMedia(context.Background(), []string{"-i", "in", "out"})
	require.Error(t, err)
	_, err = voiceNote(context.Background(), "in", "out")
	require.Error(t, err)
	_, err = runFFProbe("in")
	require.Error(t, err)
	_, err = runFFMpeg("-i", "in")
	require.Error(t, err)
	require.Less(t, time.Since(start), 5*time.Second)
	b, err := os.ReadFile(pid)
	require.NoError(t, err)
	children := strings.Fields(string(b))
	require.Len(t, children, 5)
	for _, c := range children {
		n, err := strconv.Atoi(c)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			if syscall.Kill(n, 0) != nil {
				return true
			}
			stat, _ := os.ReadFile("/proc/" + c + "/stat") // dead, and not yet collected by init
			return strings.Contains(string(stat), ") Z ")
		}, 2*time.Second, 20*time.Millisecond, "child %s still runs", c)
	}
	// A request that is given up stops its tool at once.
	mediaConvertWait = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, err = convertMedia(ctx, []string{"-i", "in", "out"})
	require.Error(t, err)
	require.Less(t, time.Since(start), 3*time.Second)
}
