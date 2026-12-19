package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const (
	waveFormatPCM        uint16 = 0x0001
	waveFormatIEEEFloat  uint16 = 0x0003
	waveFormatExtensible uint16 = 0xFFFE
)

type wavInfo struct {
	AudioFormat   uint16
	Channels      uint16
	SampleRate    uint32
	BitsPerSample uint16
	IsFloat       bool
}

type convertStats struct {
	converted int
	skipped   int
	failed    int
}

func main() {
	exitCode := run()
	waitForEnter()
	os.Exit(exitCode)
}

func run() int {
	exePath, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "エラー: 実行ファイルのパス取得に失敗しました: %v\n", err)
		return 1
	}
	baseDir := filepath.Dir(exePath)

	ffmpegPath, err := findFFmpeg(baseDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "エラー: %v\n", err)
		return 1
	}

	wavFiles, err := findWAVFiles(baseDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "エラー: フォルダの読み込みに失敗しました: %v\n", err)
		return 1
	}

	fmt.Printf("対象フォルダ: %s\n", baseDir)
	fmt.Printf("使用 ffmpeg : %s\n", ffmpegPath)
	fmt.Printf("検出ファイル: %d 件\n\n", len(wavFiles))

	if len(wavFiles) == 0 {
		fmt.Println("変換対象の .wav ファイルが見つかりませんでした。")
		return 0
	}

	var stats convertStats
	var failedList []string

	for i, wavPath := range wavFiles {
		name := filepath.Base(wavPath)
		outPath := replaceExt(wavPath, ".webm")
		outName := filepath.Base(outPath)

		fmt.Printf("[%d/%d] %s\n", i+1, len(wavFiles), name)

		if _, err := os.Stat(outPath); err == nil {
			fmt.Printf("  -> スキップ: %s は既に存在します\n", outName)
			stats.skipped++
			continue
		}

		info, parseErr := parseWAVInfo(wavPath)
		bitrate := chooseBitrateKbps(info)
		if parseErr != nil {
			fmt.Printf("  -> 警告: WAVヘッダ解析に失敗したため既定ビットレート(%dkbps)を使用します (%v)\n", bitrate, parseErr)
		} else {
			formatLabel := fmt.Sprintf("%dch / %dHz / %dbit", info.Channels, info.SampleRate, info.BitsPerSample)
			if info.IsFloat {
				formatLabel += " float"
			}
			fmt.Printf("  -> 入力情報: %s -> Opus VBR %dkbps\n", formatLabel, bitrate)
		}

		if err := convertWAVToWebM(ffmpegPath, wavPath, outPath, bitrate); err != nil {
			fmt.Fprintf(os.Stderr, "  -> 失敗: %v\n", err)
			stats.failed++
			failedList = append(failedList, fmt.Sprintf("%s: %v", name, err))
			continue
		}

		fmt.Printf("  -> 完了: %s\n", outName)
		stats.converted++
	}

	fmt.Println()
	fmt.Printf("処理完了: 成功 %d 件 / スキップ %d 件 / 失敗 %d 件\n", stats.converted, stats.skipped, stats.failed)
	if len(failedList) > 0 {
		fmt.Println("\n失敗したファイル:")
		for _, item := range failedList {
			fmt.Printf("  - %s\n", item)
		}
		return 1
	}

	return 0
}

func findFFmpeg(baseDir string) (string, error) {
	local := filepath.Join(baseDir, "ffmpeg.exe")
	if info, err := os.Stat(local); err == nil && !info.IsDir() {
		return filepath.Abs(local)
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p, nil
	}
	return "", errors.New("ffmpeg.exe が実行フォルダおよび PATH に見つかりませんでした")
}

func findWAVFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.EqualFold(filepath.Ext(name), ".wav") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	sort.Strings(files)
	return files, nil
}

func replaceExt(path, newExt string) string {
	ext := filepath.Ext(path)
	return strings.TrimSuffix(path, ext) + newExt
}

func parseWAVInfo(path string) (wavInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return wavInfo{}, err
	}
	defer f.Close()

	var riffHeader [12]byte
	if _, err := io.ReadFull(f, riffHeader[:]); err != nil {
		return wavInfo{}, fmt.Errorf("RIFFヘッダを読み込めません: %w", err)
	}
	riffID := string(riffHeader[0:4])
	waveID := string(riffHeader[8:12])
	if (riffID != "RIFF" && riffID != "RF64") || waveID != "WAVE" {
		return wavInfo{}, fmt.Errorf("WAV形式ではありません (%s/%s)", riffID, waveID)
	}

	for {
		var chunkHeader [8]byte
		if _, err := io.ReadFull(f, chunkHeader[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return wavInfo{}, errors.New("fmt チャンクが見つかりませんでした")
			}
			return wavInfo{}, err
		}

		chunkID := string(chunkHeader[0:4])
		chunkSize := int64(binary.LittleEndian.Uint32(chunkHeader[4:8]))

		if chunkID == "fmt " {
			if chunkSize < 16 {
				return wavInfo{}, fmt.Errorf("fmt チャンクサイズが不正です (%d)", chunkSize)
			}
			readSize := chunkSize
			if readSize > 64 {
				readSize = 64
			}
			buf := make([]byte, readSize)
			if _, err := io.ReadFull(f, buf); err != nil {
				return wavInfo{}, fmt.Errorf("fmt チャンクの読み込みに失敗しました: %w", err)
			}

			audioFormat := binary.LittleEndian.Uint16(buf[0:2])
			channels := binary.LittleEndian.Uint16(buf[2:4])
			sampleRate := binary.LittleEndian.Uint32(buf[4:8])
			bitsPerSample := binary.LittleEndian.Uint16(buf[14:16])

			isFloat := audioFormat == waveFormatIEEEFloat
			if audioFormat == waveFormatExtensible && len(buf) >= 26 {
				subFormat := binary.LittleEndian.Uint16(buf[24:26])
				if subFormat == waveFormatIEEEFloat {
					isFloat = true
				}
			}

			return wavInfo{
				AudioFormat:   audioFormat,
				Channels:      channels,
				SampleRate:    sampleRate,
				BitsPerSample: bitsPerSample,
				IsFloat:       isFloat,
			}, nil
		}

		skip := chunkSize
		if skip%2 == 1 {
			skip++
		}
		if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
			return wavInfo{}, fmt.Errorf("チャンクのスキップに失敗しました: %w", err)
		}
	}
}

// chooseBitrateKbps returns an Opus VBR target bitrate in kbps based on source WAV channels and bit depth.
func chooseBitrateKbps(info wavInfo) int {
	if info.Channels == 0 {
		return 192
	}

	hiRes := info.BitsPerSample >= 24 || info.IsFloat

	var perChannel int
	if hiRes {
		perChannel = 128
	} else {
		perChannel = 96
	}

	bitrate := int(info.Channels) * perChannel
	if bitrate > 510 {
		bitrate = 510
	}
	return bitrate
}

func convertWAVToWebM(ffmpegPath, wavPath, outPath string, bitrateKbps int) error {
	tmpPath := outPath + ".tmp"
	_ = os.Remove(tmpPath)

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-y",
		"-i", wavPath,
		"-vn",
		"-map_metadata", "-1",
		"-c:a", "libopus",
		"-vbr", "on",
		"-compression_level", "10",
		"-b:a", fmt.Sprintf("%dk", bitrateKbps),
		"-f", "webm",
		tmpPath,
	}

	cmd := exec.Command(ffmpegPath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.Remove(tmpPath)
		msg := strings.TrimSpace(string(output))
		if msg != "" {
			return fmt.Errorf("ffmpeg 終了エラー (%v): %s", err, msg)
		}
		return fmt.Errorf("ffmpeg 終了エラー: %w", err)
	}

	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("出力ファイルの確定に失敗しました: %w", err)
	}

	return nil
}

func waitForEnter() {
	fmt.Print("\nEnterキーを押して終了...")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}
