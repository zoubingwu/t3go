package server

import (
	"fmt"
	"os"
	"strings"
	"time"
)

type releaseDownloadProgress struct {
	total      int64
	downloaded int64
	lastDraw   time.Time
}

func (p *releaseDownloadProgress) Write(data []byte) (int, error) {
	p.downloaded += int64(len(data))
	if time.Since(p.lastDraw) >= 100*time.Millisecond {
		p.render()
	}
	return len(data), nil
}

func (p *releaseDownloadProgress) render() {
	p.lastDraw = time.Now()
	const mebibyte = 1 << 20
	downloaded := float64(p.downloaded) / mebibyte
	if p.total <= 0 {
		fmt.Fprintf(os.Stderr, "\rDownloading t3go %.1f MiB", downloaded)
		return
	}
	const width = 16
	percent := min(100, p.downloaded*100/p.total)
	filled := int(percent) * width / 100
	bar := strings.Repeat("#", filled) + strings.Repeat("-", width-filled)
	fmt.Fprintf(os.Stderr, "\rDownloading t3go [%s] %3d%% (%.1f/%.1f MiB)", bar, percent, downloaded, float64(p.total)/mebibyte)
}
