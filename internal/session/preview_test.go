package session

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

// makeTestJPEG 生成测试图：纯色背景，可选画一个 20px/2px 边框的红圈（模拟虚拟光标）。
func makeTestJPEG(w, h int, bg color.RGBA, circle bool, cx, cy int, quality int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, bg)
		}
	}
	if circle {
		for y := cy - 10; y <= cy+10; y++ {
			for x := cx - 10; x <= cx+10; x++ {
				dx, dy := x-cx, y-cy
				d2 := dx*dx + dy*dy
				if d2 >= 64 && d2 <= 100 {
					img.Set(x, y, color.RGBA{255, 0, 0, 255})
				}
			}
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
	return buf.Bytes()
}

// TestIsBlackJPEGRedCursor 锁定 1.0.51 回归修复：
// 纯黑播放画面上的红圈不能被误判为黑屏而丢弃（否则面板光标看起来不动）。
func TestIsBlackJPEGRedCursor(t *testing.T) {
	black := color.RGBA{0, 0, 0, 255}
	cases := []struct {
		name  string
		data  []byte
		black bool // isBlackJPEG 的期望返回值
	}{
		{"纯黑无红圈", makeTestJPEG(1920, 1080, black, false, 0, 0, 82), true},
		{"纯黑+红圈中心", makeTestJPEG(1920, 1080, black, true, 960, 540, 82), false},
		{"纯黑+红圈左上", makeTestJPEG(1920, 1080, black, true, 320, 180, 82), false},
		{"纯黑+红圈边缘", makeTestJPEG(1920, 1080, black, true, 100, 100, 82), false},
		{"红圈低质量q45", makeTestJPEG(1920, 1080, black, true, 960, 540, 45), false},
		{"缩略图+红圈", makeTestJPEG(1004, 748, black, true, 500, 374, 82), false},
		{"深灰无红圈", makeTestJPEG(1920, 1080, color.RGBA{20, 20, 20, 255}, false, 0, 0, 82), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isBlackJPEG(tc.data); got != tc.black {
				t.Fatalf("isBlackJPEG=%v, want %v（%d KB）", got, tc.black, len(tc.data)/1024)
			}
		})
	}
}

// TestIsBlackJPEGBrightNotDecoded 亮色大图体积超阈值，应直接判为非黑屏（不付解码成本）。
func TestIsBlackJPEGBrightNotDecoded(t *testing.T) {
	data := makeTestJPEG(1920, 1080, color.RGBA{200, 200, 200, 255}, false, 0, 0, 82)
	if len(data) < 48*1024 {
		t.Fatalf("测试前提不成立：亮色图应大于 48KB，实际 %d KB", len(data)/1024)
	}
	if isBlackJPEG(data) {
		t.Fatal("亮色大图不应判为黑屏")
	}
}
