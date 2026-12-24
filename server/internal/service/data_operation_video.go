package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	ffmpegExecutable          = "/usr/bin/ffmpeg"
	ffprobeExecutable         = "/usr/bin/ffprobe"
	videoProcessTimeout       = 20 * time.Minute
	videoTaskTimeout          = 2 * time.Hour
	maxVideoDurationSeconds   = 4 * 60 * 60
	maxVideoInputPixels       = int64(100_000_000)
	maxVideoCommandOutputSize = 64 << 10
)

type videoStream struct {
	CodecType string `json:"codec_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

type videoProbe struct {
	Streams []videoStream `json:"streams"`
	Format  struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

type videoFrameRecord struct {
	FrameIndex   int     `json:"frame_index"`
	Timestamp    float64 `json:"timestamp_seconds"`
	RelativePath string  `json:"relative_path"`
	SourceWidth  int     `json:"source_width"`
	SourceHeight int     `json:"source_height"`
	OutputWidth  int     `json:"output_width"`
	OutputHeight int     `json:"output_height"`
	SizeBytes    int64   `json:"size_bytes"`
	SHA256       string  `json:"sha256"`
}

type videoFrameManifest struct {
	Operation       string             `json:"operation"`
	FFmpegVersion   string             `json:"ffmpeg_version"`
	InputFileID     string             `json:"input_file_id"`
	InputPath       string             `json:"input_path"`
	InputSHA256     string             `json:"input_sha256"`
	IntervalSeconds float64            `json:"interval_seconds"`
	StartSeconds    float64            `json:"start_seconds"`
	EndSeconds      float64            `json:"end_seconds"`
	OutputFormat    string             `json:"output_format"`
	Frames          []videoFrameRecord `json:"frames"`
}

type cappedBuffer struct {
	buffer    bytes.Buffer
	remaining int
}

func (b *cappedBuffer) Write(data []byte) (int, error) {
	originalLength := len(data)
	if b.remaining > 0 {
		count := len(data)
		if count > b.remaining {
			count = b.remaining
		}
		_, _ = b.buffer.Write(data[:count])
		b.remaining -= count
	}
	return originalLength, nil
}

func (b *cappedBuffer) String() string {
	return b.buffer.String()
}

func runVideoCommand(ctx context.Context, executable string, args ...string) (string, error) {
	return runVideoCommandWithInput(ctx, executable, nil, args...)
}

func runVideoCommandWithInput(ctx context.Context, executable string, input io.Reader, args ...string) (string, error) {
	commandCtx, cancel := context.WithTimeout(ctx, videoProcessTimeout)
	defer cancel()
	command := exec.CommandContext(commandCtx, executable, args...)
	command.Stdin = input
	command.Env = []string{"LANG=C", "LC_ALL=C", "PATH=/usr/bin:/bin"}
	stdout := &cappedBuffer{remaining: maxVideoCommandOutputSize}
	stderr := &cappedBuffer{remaining: maxVideoCommandOutputSize}
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		return stdout.String(), fmt.Errorf("video command failed: %w", err)
	}
	return stdout.String(), nil
}

func videoDemuxer(relativePath string) (string, bool) {
	switch strings.ToLower(pathExt(relativePath)) {
	case ".m4v", ".mov", ".mp4":
		return "mov", true
	case ".mkv", ".webm":
		return "matroska", true
	case ".avi":
		return "avi", true
	case ".mpeg", ".mpg":
		return "mpeg", true
	case ".ts":
		return "mpegts", true
	default:
		return "", false
	}
}

func probeVideo(ctx context.Context, input DataOperationFile, localPath string) (videoProbe, float64, error) {
	demuxer, supported := videoDemuxer(input.RelativePath)
	if !supported {
		return videoProbe{}, 0, ErrDataOperationInvalid
	}
	file, err := os.Open(localPath)
	if err != nil {
		return videoProbe{}, 0, err
	}
	defer file.Close()
	output, err := runVideoCommandWithInput(ctx, ffprobeExecutable, file,
		"-v", "error", "-protocol_whitelist", "pipe", "-f", demuxer,
		"-threads", "1", "-max_alloc", "536870912", "-max_pixels", "100000000",
		"-show_entries", "format=duration:stream=codec_type,width,height",
		"-of", "json", "pipe:0",
	)
	if err != nil {
		return videoProbe{}, 0, err
	}
	var result videoProbe
	if json.Unmarshal([]byte(output), &result) != nil || len(result.Streams) == 0 || len(result.Streams) > 16 {
		return videoProbe{}, 0, ErrDataOperationInvalid
	}
	videoStreams := 0
	for _, stream := range result.Streams {
		if stream.CodecType == "video" {
			videoStreams++
		}
	}
	if videoStreams != 1 {
		return videoProbe{}, 0, ErrDataOperationInvalid
	}
	duration, err := strconv.ParseFloat(result.Format.Duration, 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration <= 0 || duration > maxVideoDurationSeconds {
		return videoProbe{}, 0, ErrDataOperationInvalid
	}
	stream := videoStreamDimensions(result)
	if stream.Width <= 0 || stream.Height <= 0 || stream.Width > 32768 || stream.Height > 32768 ||
		int64(stream.Width)*int64(stream.Height) > maxVideoInputPixels {
		return videoProbe{}, 0, ErrAssetQuota
	}
	return result, duration, nil
}

func extractVideoFrames(
	ctx context.Context,
	files []DataOperationFile,
	local map[string]string,
	outputDir string,
	options videoFrameOptions,
	onProgress func(int, int, int64, int64, string, dataOperationReport) error,
) ([]localDataOperationOutput, dataOperationReport, error) {
	operationCtx, cancel := context.WithTimeout(ctx, videoTaskTimeout)
	defer cancel()
	ctx = operationCtx
	report := dataOperationReport{Issues: []dataOperationIssue{}}
	versionOutput, err := runVideoCommand(ctx, ffmpegExecutable, "-version")
	if err != nil {
		return nil, report, err
	}
	ffmpegVersion := strings.TrimSpace(strings.SplitN(versionOutput, "\n", 2)[0])
	if ffmpegVersion == "" || len(ffmpegVersion) > 200 {
		return nil, report, ErrDataOperationInvalid
	}

	outputs := make([]localDataOperationOutput, 0)
	var totalPixels int64
	var totalBytes int64
	var totalInputBytes int64
	for _, file := range files {
		totalInputBytes += file.SizeBytes
	}
	var completedInputBytes int64
	for index, input := range files {
		if err := ctx.Err(); err != nil {
			return nil, report, err
		}
		inputPath := local[input.ID]
		probe, duration, err := probeVideo(ctx, input, inputPath)
		if err != nil {
			report.Issues = appendBoundedIssue(report.Issues, dataOperationIssue{FileID: input.ID, Path: input.RelativePath, Code: videoIssueCode(err)})
			completedInputBytes += input.SizeBytes
			if err := onProgress(index+1, len(files), completedInputBytes, totalInputBytes, input.RelativePath, report); err != nil {
				return nil, report, err
			}
			continue
		}
		end := duration
		if options.EndSeconds != nil && *options.EndSeconds < end {
			end = *options.EndSeconds
		}
		if options.StartSeconds >= end {
			report.Issues = appendBoundedIssue(report.Issues, dataOperationIssue{FileID: input.ID, Path: input.RelativePath, Code: "invalid_video_range"})
			completedInputBytes += input.SizeBytes
			if err := onProgress(index+1, len(files), completedInputBytes, totalInputBytes, input.RelativePath, report); err != nil {
				return nil, report, err
			}
			continue
		}
		remainingFrames := options.MaxFrames - report.FramesExtracted
		if remainingFrames < 1 {
			return nil, report, ErrAssetQuota
		}
		stream := videoStreamDimensions(probe)
		scale := math.Min(1, math.Min(float64(options.MaxWidth)/float64(stream.Width), float64(options.MaxHeight)/float64(stream.Height)))
		predictedWidth := max(2, int(math.Floor(float64(stream.Width)*scale/2))*2)
		predictedHeight := max(2, int(math.Floor(float64(stream.Height)*scale/2))*2)
		predictedFrames := int(math.Ceil((end-options.StartSeconds)/options.IntervalSeconds)) + 1
		if predictedFrames > remainingFrames ||
			int64(predictedWidth)*int64(predictedHeight) > (options.MaxTotalPixels-totalPixels)/int64(predictedFrames) {
			return nil, report, ErrAssetQuota
		}

		base := sanitizeArchiveBase(strings.TrimSuffix(path.Base(input.RelativePath), path.Ext(input.RelativePath)))
		fileToken := strings.ReplaceAll(input.ID, "-", "")
		if len(fileToken) < 32 {
			return nil, report, ErrDataOperationInvalid
		}
		videoDirName := base + "_" + fileToken
		videoDir := filepath.Join(outputDir, "frames", videoDirName)
		if err := os.MkdirAll(videoDir, 0700); err != nil {
			return nil, report, err
		}
		if err := runVideoFrameExtraction(ctx, inputPath, videoDir, demuxerForVideo(input.RelativePath), options, end-options.StartSeconds, remainingFrames+1); err != nil {
			_ = os.RemoveAll(videoDir)
			if ctx.Err() != nil {
				return nil, report, ctx.Err()
			}
			report.Issues = appendBoundedIssue(report.Issues, dataOperationIssue{FileID: input.ID, Path: input.RelativePath, Code: "video_decode_failed"})
			completedInputBytes += input.SizeBytes
			if err := onProgress(index+1, len(files), completedInputBytes, totalInputBytes, input.RelativePath, report); err != nil {
				return nil, report, err
			}
			continue
		}
		entries, err := os.ReadDir(videoDir)
		if err != nil {
			return nil, report, err
		}
		if len(entries) == 0 {
			_ = os.RemoveAll(videoDir)
			report.Issues = appendBoundedIssue(report.Issues, dataOperationIssue{FileID: input.ID, Path: input.RelativePath, Code: "video_no_frames"})
			completedInputBytes += input.SizeBytes
			if err := onProgress(index+1, len(files), completedInputBytes, totalInputBytes, input.RelativePath, report); err != nil {
				return nil, report, err
			}
			continue
		}
		if len(entries) > remainingFrames {
			return nil, report, ErrAssetQuota
		}

		videoOutputs := make([]localDataOperationOutput, 0, len(entries)+1)
		frames := make([]videoFrameRecord, 0, len(entries))
		var videoPixels int64
		var videoBytes int64
		for index, entry := range entries {
			if err := ctx.Err(); err != nil {
				return nil, report, err
			}
			expectedName := fmt.Sprintf("frame_%06d.%s", index+1, options.OutputFormat)
			if entry.Name() != expectedName || !entry.Type().IsRegular() {
				_ = os.RemoveAll(videoDir)
				return nil, report, ErrDataOperationInvalid
			}
			localPath := filepath.Join(videoDir, entry.Name())
			declaration, width, height, err := inspectVideoFrame(localPath, options)
			if err != nil {
				if errors.Is(err, ErrAssetQuota) {
					return nil, report, err
				}
				_ = os.RemoveAll(videoDir)
				report.Issues = appendBoundedIssue(report.Issues, dataOperationIssue{FileID: input.ID, Path: input.RelativePath, Code: "video_frame_invalid"})
				videoOutputs = nil
				break
			}
			pixels := int64(width) * int64(height)
			if pixels > options.MaxTotalPixels-totalPixels-videoPixels || declaration.SizeBytes > maxExtractedTotalBytes-totalBytes-videoBytes {
				return nil, report, ErrAssetQuota
			}
			videoPixels += pixels
			videoBytes += declaration.SizeBytes
			relativePath := path.Join("frames", videoDirName, entry.Name())
			declaration.RelativePath = relativePath
			videoOutputs = append(videoOutputs, localDataOperationOutput{declaration: declaration, localPath: localPath})
			frames = append(frames, videoFrameRecord{
				FrameIndex:   index + 1,
				Timestamp:    options.StartSeconds + float64(index)*options.IntervalSeconds,
				RelativePath: relativePath, SourceWidth: stream.Width, SourceHeight: stream.Height,
				OutputWidth: width, OutputHeight: height, SizeBytes: declaration.SizeBytes, SHA256: declaration.SHA256,
			})
		}
		if len(videoOutputs) == 0 {
			completedInputBytes += input.SizeBytes
			if err := onProgress(index+1, len(files), completedInputBytes, totalInputBytes, input.RelativePath, report); err != nil {
				return nil, report, err
			}
			continue
		}
		manifest := videoFrameManifest{
			Operation: "extract_video_frames", FFmpegVersion: ffmpegVersion,
			InputFileID: input.ID, InputPath: input.RelativePath, InputSHA256: input.SHA256,
			IntervalSeconds: options.IntervalSeconds, StartSeconds: options.StartSeconds,
			EndSeconds: end, OutputFormat: options.OutputFormat, Frames: frames,
		}
		manifestBytes, err := json.Marshal(manifest)
		if err != nil || len(manifestBytes) > 2<<20 {
			return nil, report, ErrAssetQuota
		}
		manifestPath := filepath.Join(videoDir, "manifest.json")
		if err := os.WriteFile(manifestPath, manifestBytes, 0600); err != nil {
			return nil, report, err
		}
		manifestDigest := sha256.Sum256(manifestBytes)
		manifestDeclaration := dataOperationOutput{
			RelativePath: path.Join("frames", videoDirName, "manifest.json"), Role: "metadata",
			ContentType: "application/json", SizeBytes: int64(len(manifestBytes)), SHA256: hex.EncodeToString(manifestDigest[:]),
		}
		videoBytes += manifestDeclaration.SizeBytes
		if videoBytes > maxExtractedTotalBytes-totalBytes {
			return nil, report, ErrAssetQuota
		}
		videoOutputs = append(videoOutputs, localDataOperationOutput{declaration: manifestDeclaration, localPath: manifestPath})
		if len(outputs)+len(videoOutputs) > maxExtractedFiles {
			return nil, report, ErrAssetQuota
		}
		outputs = append(outputs, videoOutputs...)
		totalPixels += videoPixels
		totalBytes += videoBytes
		report.VideosProcessed++
		report.FramesExtracted += len(frames)
		report.OutputFiles = len(outputs)
		report.OutputBytes = totalBytes
		completedInputBytes += input.SizeBytes
		if err := onProgress(index+1, len(files), completedInputBytes, totalInputBytes, input.RelativePath, report); err != nil {
			return nil, report, err
		}
	}
	if len(outputs) == 0 {
		return nil, report, ErrDataOperationInvalid
	}
	sort.Slice(outputs, func(i, j int) bool { return outputs[i].declaration.RelativePath < outputs[j].declaration.RelativePath })
	report.OutputFiles = len(outputs)
	report.OutputBytes = totalBytes
	report.ProcessingVersion = ffmpegVersion
	return outputs, report, nil
}

func demuxerForVideo(relativePath string) string {
	demuxer, _ := videoDemuxer(relativePath)
	return demuxer
}

func videoStreamDimensions(probe videoProbe) videoStream {
	for _, stream := range probe.Streams {
		if stream.CodecType == "video" {
			return stream
		}
	}
	return videoStream{}
}

func runVideoFrameExtraction(ctx context.Context, inputPath, outputDir, demuxer string, options videoFrameOptions, duration float64, frameLimit int) error {
	filter := fmt.Sprintf(
		"fps=1/%s,scale='min(iw,%d)':'min(ih,%d)':force_original_aspect_ratio=decrease:force_divisible_by=2",
		strconv.FormatFloat(options.IntervalSeconds, 'f', -1, 64), options.MaxWidth, options.MaxHeight,
	)
	extension := options.OutputFormat
	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error", "-protocol_whitelist", "pipe",
		"-threads", "1", "-max_alloc", "536870912", "-max_pixels", "100000000",
		"-f", demuxer, "-i", "pipe:0", "-ss", strconv.FormatFloat(options.StartSeconds, 'f', -1, 64),
		"-t", strconv.FormatFloat(duration, 'f', -1, 64), "-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", filter, "-frames:v", strconv.Itoa(frameLimit), "-threads", "1", "-filter_threads", "1",
		"-start_number", "1", "-y",
	}
	if options.OutputFormat == "jpeg" {
		args = append(args, "-q:v", "3")
	} else {
		args = append(args, "-compression_level", "6")
	}
	args = append(args, "-f", "image2", filepath.Join(outputDir, "frame_%06d."+extension))
	input, err := os.Open(inputPath)
	if err != nil {
		return err
	}
	defer input.Close()
	_, err = runVideoCommandWithInput(ctx, ffmpegExecutable, input, args...)
	return err
}

func inspectVideoFrame(filePath string, options videoFrameOptions) (dataOperationOutput, int, int, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return dataOperationOutput{}, 0, 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > maxExtractedFileBytes {
		return dataOperationOutput{}, 0, 0, ErrAssetQuota
	}
	config, format, err := image.DecodeConfig(io.LimitReader(file, info.Size()))
	if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width > options.MaxWidth || config.Height > options.MaxHeight ||
		(format != "jpeg" && format != "png") {
		return dataOperationOutput{}, 0, 0, ErrDataOperationInvalid
	}
	hasher := sha256.New()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return dataOperationOutput{}, 0, 0, err
	}
	if _, err := io.Copy(hasher, io.LimitReader(file, info.Size()+1)); err != nil {
		return dataOperationOutput{}, 0, 0, err
	}
	contentType := "image/jpeg"
	if format == "png" {
		contentType = "image/png"
	}
	return dataOperationOutput{
		Role: "data", ContentType: contentType, SizeBytes: info.Size(), SHA256: hex.EncodeToString(hasher.Sum(nil)),
	}, config.Width, config.Height, nil
}

func videoIssueCode(err error) string {
	if errors.Is(err, ErrAssetQuota) {
		return "video_resource_limit"
	}
	if errors.Is(err, ErrDataOperationInvalid) {
		return "video_metadata_invalid"
	}
	return "video_probe_failed"
}
