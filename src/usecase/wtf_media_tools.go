package usecase

import (
	"context"
	"os/exec"
	"time"
)

// WTF: every program run on a file somebody sent goes through here. The file
// decides what these programs do, so they get a time limit, are killed together
// with whatever they started, and open only a plain media file: never a playlist
// or any other list of further files and addresses.

var ( // tests shorten them
	mediaReadWait    = 30 * time.Second // looking at a file, or taking one picture from it
	mediaConvertWait = 2 * time.Minute  // converting all of it; a request's own deadline may come first
)

const (
	mediaInputs = "mov,matroska,webm,avi,asf,flv,mpegts,mpeg,ogg,mp3,aac,amr,flac,wav,w64,caf,aiff,gif"
	// stickerInputs is for the PNG written here just before.
	stickerInputs = "image2,png_pipe"
)

// mediaCommand is exec.CommandContext that leaves no child running.
func mediaCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second // do not wait for a child that holds the output open
	killWithChildren(cmd)
	return cmd
}

// onlyInputs puts what may be opened before args: ffmpeg applies it to the input that follows.
func onlyInputs(formats string, args []string) []string {
	return append([]string{"-protocol_whitelist", "file", "-format_whitelist", formats}, args...)
}

func ffmpegCommand(ctx context.Context, formats string, args ...string) *exec.Cmd {
	return mediaCommand(ctx, "ffmpeg", onlyInputs(formats, args)...)
}

func takeVideoThumbnail(ctx context.Context, videoPath, picturePath string) error {
	ctx, cancel := context.WithTimeout(ctx, mediaReadWait)
	defer cancel()
	return ffmpegCommand(ctx, mediaInputs, "-i", videoPath, "-ss", "00:00:01.000", "-vframes", "1", picturePath).Run()
}

// convertMedia runs ffmpeg with buildVideoTranscodeArgs's args and returns what it said.
func convertMedia(ctx context.Context, args []string) (output string, err error) {
	ctx, cancel := context.WithTimeout(ctx, mediaConvertWait)
	defer cancel()
	out, err := ffmpegCommand(ctx, mediaInputs, args...).CombinedOutput()
	return string(out), err
}

// voiceNote converts a sound file to what WhatsApp needs for one: Opus, 48 kHz, mono.
func voiceNote(ctx context.Context, inputPath, outputPath string) (output string, err error) {
	return convertMedia(ctx, []string{"-i", inputPath, "-c:a", "libopus", "-b:a", "64k", "-vbr", "on",
		"-application", "voip", "-ar", "48000", "-ac", "1", "-y", outputPath})
}
