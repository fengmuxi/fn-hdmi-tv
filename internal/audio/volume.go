package audio

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// defaultAmixer 是包内自带的 amixer 可执行文件路径，调用方未指定时使用。
const defaultAmixer = "runtime/bin/amixer"

// Controls 列出指定声卡上可调音量的控件名。
// amixer 为包内自带的 amixer 路径，为空时用默认路径。
func Controls(amixer string, card int) ([]string, error) {
	out, err := apply(amixer, "-c", strconv.Itoa(card), "scontrols")
	if err != nil {
		return nil, err
	}
	ctls := pickControls(out)
	if len(ctls) == 0 {
		return nil, fmt.Errorf("声卡 %d 无可用音量控件", card)
	}
	return ctls, nil
}

// ApplyVolume 用 amixer 把控制件音量设为 vol（0-100）并解除静音，
// 并从 amixer 的 stdout 中解析读回的百分比，返回实际生效值。
// control 为空时自动挑选控件：HDMI 路径上常同时存在音量控件与 Playback Switch
// （如 'IEC958' 与 'IEC958,1'），只设第一个会漏掉真正控制静音的开关，
// 所以对前 3 个候选都执行一遍（单个失败不中断）。
// 只设音量不解除静音是很多机器「投屏没声音」的根因：HDMI 的 IEC958/PCM
// 默认常常是 muted，sset 改音量并不会把它打开。
func ApplyVolume(amixer string, card int, control string, vol int) (int, error) {
	if vol < 0 {
		vol = 0
	}
	if vol > 100 {
		vol = 100
	}
	if control != "" {
		return setControl(amixer, card, control, vol)
	}
	ctls, err := Controls(amixer, card)
	if err != nil {
		return 0, err
	}
	applied, last := 0, 0
	var firstErr error
	for i, c := range ctls {
		if i >= 3 {
			break
		}
		actual, err := setControl(amixer, card, c, vol)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		applied++
		last = actual
	}
	if applied == 0 {
		if firstErr == nil {
			firstErr = errors.New("没有可用的音量控件")
		}
		return 0, firstErr
	}
	return last, nil
}

// setControl 设置单个控件的音量并解除静音，并发起一次回读解析实际百分比。
// 开关型控件（如 IEC958 Playback Switch）不接受百分比，退化为只 unmute。
func setControl(amixer string, card int, control string, vol int) (int, error) {
	out, err := apply(amixer, "-c", strconv.Itoa(card), "sset", control, fmt.Sprintf("%d%%", vol), "unmute")
	if err != nil {
		// 开关型控件（如 IEC958 Playback Switch）不接受百分比：只解除静音。
		if _, e2 := apply(amixer, "-c", strconv.Itoa(card), "sset", control, "unmute"); e2 == nil {
			return vol, nil
		}
		// 再退一步：控件不支持 unmute 参数时，只设音量（旧行为）。
		out, err = apply(amixer, "-c", strconv.Itoa(card), "sset", control, fmt.Sprintf("%d%%", vol))
		if err != nil {
			return 0, err
		}
	}
	// sset 输出形如 "Front Left: Playback 52428 [80%] [0.00dB] [on]"，取第一个百分比。
	actual := vol
	if i := strings.Index(out, "["); i >= 0 {
		if j := strings.Index(out[i:], "%"); j > 1 {
			if n, err := strconv.Atoi(out[i+1 : i+j]); err == nil {
				actual = n
			}
		}
	}
	return actual, nil
}

// apply 执行 amixer 并返回其标准输出。
func apply(amixer string, args ...string) (string, error) {
	bin := amixer
	if bin == "" {
		bin = defaultAmixer
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return "", errors.New("未找到 amixer")
	}
	cmd := exec.Command(resolved, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	return stdout.String(), nil
}
