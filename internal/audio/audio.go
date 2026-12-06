// Package audio 负责枚举 ALSA 声卡与 PCM、识别 HDMI 输出，并生成 ALSA 配置片段。
package audio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// 常用的 /proc/asound 路径。
const (
	procCards = "/proc/asound/cards"
	procPCM   = "/proc/asound/pcm"
)

// pcmName 是写出的 ALSA 配置里定义的 PCM 别名，
// 与 Chromium 参数 --alsa-output-device=hdmiout 对应。
const pcmName = "hdmiout"

// cardLineRe 匹配 /proc/asound/cards 中的声卡行，如 " 0 [HDMI]: HDA-Intel - HDMI"。
var cardLineRe = regexp.MustCompile(`^\s*(\d+)\s+\[([^\]]+)\]:\s*(.*)$`)

// Kind 是输出设备的分类。
type Kind string

const (
	KindHDMI   Kind = "hdmi"   // HDMI 输出
	KindIEC958 Kind = "iec958" // 数字输出
	KindAnalog Kind = "analog" // 模拟输出
	KindOther  Kind = "other"  // 其他
)

// cardInfo 是 /proc/asound/cards 中的一张声卡。
type cardInfo struct {
	ID   int    // 声卡编号
	Name string // 方括号内的短名，如 "HDMI"
}

// Device 描述一个可用的音频输出设备。
type Device struct {
	Name   string // 显示名，如 "HDMI 0"
	Kind   Kind   // 分类
	Card   int    // 声卡编号
	Device int    // PCM 设备编号
}

// Key 返回形如 "hw:0,3" 的设备键。
func (d Device) Key() string {
	return fmt.Sprintf("hw:%d,%d", d.Card, d.Device)
}

// String 返回可读描述。
func (d Device) String() string {
	return fmt.Sprintf("%s (card %d, device %d)", d.Name, d.Card, d.Device)
}

// classify 根据名称判断输出设备的分类。
func classify(name string) Kind {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "hdmi"):
		return KindHDMI
	case strings.Contains(n, "iec958"):
		return KindIEC958
	case strings.Contains(n, "analog"):
		return KindAnalog
	default:
		return KindOther
	}
}

// kindRank 返回分类的优先级，数字越小越优先；HDMI 最优先。
func kindRank(k Kind) int {
	switch k {
	case KindHDMI:
		return 0
	case KindIEC958:
		return 1
	case KindAnalog:
		return 2
	default:
		return 3
	}
}

// readCards 解析 /proc/asound/cards，返回声卡编号到信息的映射。
func readCards() (map[int]cardInfo, error) {
	b, err := os.ReadFile(procCards)
	if err != nil {
		return nil, err
	}
	cards := map[int]cardInfo{}
	for _, line := range strings.Split(string(b), "\n") {
		m := cardLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		id, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		cards[id] = cardInfo{ID: id, Name: strings.TrimSpace(m[2])}
	}
	return cards, nil
}

// readPCMs 解析 /proc/asound/pcm，返回支持播放的 PCM 行。
func readPCMs() ([]string, error) {
	b, err := os.ReadFile(procPCM)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if hasPlayback(line) {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("/proc/asound/pcm 为空")
	}
	return out, nil
}

// hasPlayback 判断 /proc/asound/pcm 的一行是否声明了播放能力。
func hasPlayback(line string) bool {
	return strings.Contains(line, "playback")
}

// List 枚举当前可用的音频输出设备，按优先级排序（HDMI 在前）。
func List() ([]Device, error) {
	cards, err := readCards()
	if err != nil {
		return nil, err
	}
	if len(cards) == 0 {
		return nil, errors.New("系统可能没有声卡")
	}
	lines, err := readPCMs()
	if err != nil {
		return nil, err
	}
	var devs []Device
	for _, line := range lines {
		head, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		parts := strings.Split(strings.TrimSpace(head), "-")
		if len(parts) != 2 {
			continue
		}
		card, err1 := strconv.Atoi(parts[0])
		dev, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil {
			continue
		}
		info, ok := cards[card]
		if !ok {
			continue
		}
		// 行格式形如 "00-00: ALC1220 Analog : playback 1capture 1"，取冒号间的描述。
		name := strings.TrimSpace(rest)
		if i := strings.Index(rest, " : "); i >= 0 {
			name = strings.TrimSpace(rest[:i])
		}
		if name == "" {
			name = info.Name
		}
		devs = append(devs, Device{
			Name:   name,
			Kind:   classify(name),
			Card:   card,
			Device: dev,
		})
	}
	if len(devs) == 0 {
		return nil, errors.New("系统可能没有声卡")
	}
	sort.Slice(devs, func(i, j int) bool {
		ri, rj := kindRank(devs[i].Kind), kindRank(devs[j].Kind)
		if ri != rj {
			return ri < rj
		}
		if devs[i].Card != devs[j].Card {
			return devs[i].Card < devs[j].Card
		}
		return devs[i].Device < devs[j].Device
	})
	return devs, nil
}

// Select 按配置的 deviceKey 选择输出设备；
// 为 "auto" 或空时自动选择（优先已连接显示器的 HDMI）。
// 指定的设备不存在时回退到自动选择。
func Select(deviceKey string) (*Device, error) {
	devs, err := List()
	if err != nil {
		return nil, err
	}
	if deviceKey != "" && deviceKey != "auto" {
		for i := range devs {
			if devs[i].Key() == deviceKey {
				d := devs[i]
				return &d, nil
			}
		}
	}
	// 自动选择：ELD 必须按 device 匹配。一张 HDMI 声卡常带多个 PCM
	//（HDMI 0/1/2…），只有真正接了显示器的那个 device 的 ELD 有效；
	// 早先只判断「这张卡上有任意 ELD 有效」就取第一个 HDMI，多 PCM 时会选到
	// 没接线的那个，表现为「接了 HDMI 仍然没声音」。
	var firstHDMI *Device
	for i := range devs {
		if devs[i].Kind != KindHDMI {
			continue
		}
		if firstHDMI == nil {
			d := devs[i]
			firstHDMI = &d
		}
		if hdmiDeviceConnected(devs[i].Card, devs[i].Device) {
			d := devs[i]
			return &d, nil
		}
	}
	// ELD 在部分驱动/内核下压根不生成：用户既然接了 HDMI，就该优先 HDMI，
	// 而不是回落到模拟输出（那样必然没声音）。
	if firstHDMI != nil {
		return firstHDMI, nil
	}
	d := devs[0]
	return &d, nil
}

// eldConnected 判断 ELD 文件是否表明显示器已连接。
func eldConnected(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return false
	}
	// 内容全为 0 表示 ELD 无效，即显示器并未真正连接。
	return strings.Trim(s, "0 \t\r\n") != ""
}

// hdmiDeviceConnected 判断某张声卡的某个 PCM device 是否接了显示器：
// 该 device 对应的 ELD 文件存在且内容有效。
// ELD 文件名形如 /proc/asound/card0/eld#3.0，第一个数字是 PCM device 编号。
func hdmiDeviceConnected(card, device int) bool {
	matches, err := filepath.Glob(fmt.Sprintf("/proc/asound/card%d/eld#%d.*", card, device))
	if err != nil {
		return false
	}
	for _, m := range matches {
		if eldConnected(m) {
			return true
		}
	}
	return false
}

// ELDState 返回设备的 HDMI 连接状态描述，供启动日志与诊断展示。
func ELDState(d Device) string {
	if d.Kind != KindHDMI {
		return "非 HDMI 输出"
	}
	if hdmiDeviceConnected(d.Card, d.Device) {
		return "ELD 有效（已接显示器）"
	}
	return "ELD 无效（未接显示器，或驱动/内核未生成 ELD）"
}

// pickControls 从 amixer scontrols 输出中挑出音量控件，按优先级排列。
// 先按键名解析出全部控件，再按优先级排序：HDMI 声卡常见的控件名是 IEC958/HDMI，
// 只按固定前缀匹配会漏掉（之前导致「找不到音量控件 → 没声音」）。
func pickControls(scontrols string) []string {
	prio := []string{"speaker", "headphone", "master", "pcm", "hdmi", "iec958"}
	lines := strings.Split(scontrols, "\n")
	seen := make(map[string]bool)
	var names []string
	for _, line := range lines {
		// 行形如 "Simple Mixer Control 'Speaker',0"。
		i := strings.Index(line, "'")
		j := strings.LastIndex(line, "'")
		if i < 0 || j <= i+1 {
			continue
		}
		name := line[i+1 : j]
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	var out []string
	picked := make(map[string]bool)
	for _, p := range prio {
		for _, name := range names {
			if picked[name] || !strings.Contains(strings.ToLower(name), p) {
				continue
			}
			picked[name] = true
			out = append(out, name)
		}
	}
	// 剩下的控件（名字里一个关键字都没命中）也保留，优先级最低。
	for _, name := range names {
		if !picked[name] {
			out = append(out, name)
		}
	}
	return out
}

// systemALSAConfCandidates 是系统 ALSA 主配置的常见位置（Debian/Ubuntu、部分发行版）。
var systemALSAConfCandidates = []string{
	"/usr/share/alsa/alsa.conf",
	"/etc/alsa/alsa.conf",
}

// systemALSAConf 返回存在的系统 ALSA 主配置文件；都找不到时返回空字符串。
func systemALSAConf() string {
	for _, p := range systemALSAConfCandidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// buildConfig 生成 asound.conf 的内容。
//
// systemConf 非空时在开头 include 系统主配置，这一步是「接了 HDMI 还没声音」的
// 关键修复：只要设了 ALSA_CONFIG_PATH，libasound 就**只读**这个文件，系统
// alsa.conf 里 `pcm.hw` / `pcm.plug` 等基础定义全部丢失，于是
//
//	ALSA lib confmisc.c: Unknown PCM hw:0,3
//	PcmOpen: hdmiout, No such file or directory
//
// —— slave 指向的 hw:N,M 根本没有被定义过，整条音频打不开。
// （12-02 的 chrome.log 就是这个错，当时误判成「设备号变化」。）
func buildConfig(dev *Device, systemConf string) string {
	include := ""
	if systemConf != "" {
		include = "<" + systemConf + ">\n"
	}
	return include + fmt.Sprintf(`# 输出设备: %s (card %d, device %d)
pcm.%s {
type plug
slave.pcm "hw:%d,%d"
}
pcm.!default {
type plug
slave.pcm "%s"
}
`, dev.Name, dev.Card, dev.Device, pcmName, dev.Card, dev.Device, pcmName)
}

// WriteConfig 把设备写成 ALSA 配置片段并写入 path。
// hdmiout 用 plug 而不是 hw：Chromium 以固定格式（常见 44.1kHz/立体声）打开
// 命名 PCM，裸 hw 不做法率/声道转换，遇只支持 48kHz 的 HDMI sink 会直接打不开，
// 表现为「投屏没声音」。plug 让 ALSA 自动重采样，兼容性最好。
func WriteConfig(path string, dev *Device) error {
	content := buildConfig(dev, systemALSAConf())
	// 原子落盘：Chromium 可能随时读这个文件，避免读到半截配置。
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return fmt.Errorf("写入 ALSA 配置失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("写入 ALSA 配置失败: %w", err)
	}
	return nil
}
