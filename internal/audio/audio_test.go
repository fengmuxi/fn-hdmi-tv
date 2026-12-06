package audio

import (
	"strings"
	"testing"
)

// 设了 ALSA_CONFIG_PATH 后 libasound 只读我们这一份配置：不 include 系统
// alsa.conf 就没有 pcm.hw 定义，slave.pcm "hw:N,M" 会报 Unknown PCM。
func TestBuildConfigIncludesSystemConf(t *testing.T) {
	dev := &Device{Name: "HDMI 0", Kind: KindHDMI, Card: 0, Device: 3}
	got := buildConfig(dev, "/usr/share/alsa/alsa.conf")
	if !strings.HasPrefix(got, "</usr/share/alsa/alsa.conf>\n") {
		t.Fatalf("系统配置没有放在文件开头:\n%s", got)
	}
	for _, want := range []string{
		`pcm.hdmiout {`,
		`slave.pcm "hw:0,3"`,
		`pcm.!default {`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("生成配置缺少 %q:\n%s", want, got)
		}
	}
	// include 必须在 pcm 定义之前，否则后面的覆盖关系会反。
	if strings.Index(got, "</usr/share/alsa/alsa.conf>") > strings.Index(got, "pcm.hdmiout") {
		t.Fatalf("include 出现在 pcm 定义之后:\n%s", got)
	}
}

// 找不到系统配置时不能凭空写一行 include（文件不存在会让 ALSA 加载直接失败）。
func TestBuildConfigWithoutSystemConf(t *testing.T) {
	dev := &Device{Name: "HDMI 1", Kind: KindHDMI, Card: 1, Device: 7}
	got := buildConfig(dev, "")
	if strings.Contains(got, "<") {
		t.Fatalf("系统配置缺失时不该出现 include 行:\n%s", got)
	}
	if !strings.Contains(got, `slave.pcm "hw:1,7"`) {
		t.Fatalf("设备号没有写进配置:\n%s", got)
	}
}

// HDMI 声卡的音量控件名常常是 "HDMI/DP,pcm=N" 或 "IEC958"，
// 名字里一个关键字都没命中的控件也要保留（排最后）。
func TestPickControlsPrefersHDMISwitch(t *testing.T) {
	out := "Simple mixer control 'IEC958',0\n" +
		"Simple mixer control 'HDMI/DP,pcm=3',0\n" +
		"Simple mixer control 'Capture',0\n"
	got := pickControls(out)
	if len(got) != 3 {
		t.Fatalf("控件数量不对: %v", got)
	}
	if got[0] != "HDMI/DP,pcm=3" {
		t.Fatalf("应优先 HDMI/PCM 控件: %v", got)
	}
	if got[len(got)-1] != "Capture" {
		t.Fatalf("未命中的控件应排最后: %v", got)
	}
}
