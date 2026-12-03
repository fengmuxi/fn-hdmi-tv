// audio.go 音频链：启动前选输出设备写 ALSA 配置，运行中调音量与播测试音。
package session

import (
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"fnos-hdmi/internal/audio"
	"fnos-hdmi/internal/config"
)

// audioStatusTTL 是音频状态快照的缓存周期（面板轮询 5s，扫 /proc/asound 不必每次做）。
const audioStatusTTL = 60 * time.Second

// 音频状态包级缓存（不挂在 Manager 上，契约文件不动）。
var (
	audioCacheMu  sync.Mutex
	audioCacheAt  time.Time
	audioCacheDev []AudioDevice
	audioDirty    bool
)

// audioConfig 返回当前配置里的音频设备键与音量。
func (m *Manager) audioConfig() (string, int) {
	cfg := m.store.Get()
	return cfg.AudioDevice, cfg.AudioVolume
}

// alsoConfigPath 返回写出的 ALSA 配置片段路径。
func (m *Manager) alsoConfigPath() string {
	return filepath.Join(m.paths.VarDir, "asound.conf")
}

// setAudioNote 更新音频说明。
func (m *Manager) setAudioNote(note string) {
	m.mu.Lock()
	m.audioNote = note
	m.mu.Unlock()
}

// prepareAudio 启动投屏时的音频准备：
// 选输出设备、写 ALSA 配置、套配置音量。
// 任何一步失败都不阻断投屏（声音是次要链路），只写告警日志与说明。
func (m *Manager) prepareAudio() {
	cfg := m.store.Get()
	if !cfg.AudioEnabled {
		m.setAudioNote("声音输出已关闭")
		return
	}

	dev, err := audio.Select(cfg.AudioDevice)
	if err != nil {
		m.setAudioNote("未检测到可用声卡")
		m.log.Warnf("音频准备告警: %v", err)
		return
	}

	// 写 ALSA 配置片段，Chromium 通过 --alsa-output-device=hdmiout 找到它。
	if err := audio.WriteConfig(m.alsoConfigPath(), dev); err != nil {
		m.log.Warnf("写入 ALSA 配置失败: %v", err)
	}

	// 套音量（顺带解除 HDMI 默认静音）。
	if actual, err := m.applyVolume(dev.Card, cfg.AudioVolume); err != nil {
		m.log.Warnf("设置音频音量失败: %v", err)
	} else {
		m.log.Infof("音量已设为 %d%%（设备 %s）", actual, dev.Name)
	}

	m.mu.Lock()
	m.audio = AudioStatus{Enabled: true, Device: dev.Name, Devices: m.scanAudioDevicesLocked()}
	m.audioNote = ""
	m.mu.Unlock()
	audioMarkDirty()
}

// applyVolume 对声卡 card 设置音量；控件名自动挑选。
// 返回实际生效的百分比（amixer 会四舍五入到控件步进）。
func (m *Manager) applyVolume(card, vol int) (int, error) {
	return audio.ApplyVolume(m.paths.AmixerBin(), card, "", vol)
}

// AudioStatus 返回面板的声音输出区块（带 60s 缓存；音量刚改过则立即刷新）。
func (m *Manager) AudioStatus() AudioStatus {
	if !m.store.Get().AudioEnabled {
		return AudioStatus{Enabled: false, Note: "声音输出已关闭"}
	}

	audioCacheMu.Lock()
	if !audioDirty && since(audioCacheAt) < audioStatusTTL && len(audioCacheDev) > 0 {
		devs := audioCacheDev
		audioCacheMu.Unlock()
		return AudioStatus{Enabled: true, Device: m.currentAudioNameLocked(), Devices: devs}
	}
	audioCacheMu.Unlock()

	dev, err := audio.Select(m.store.Get().AudioDevice)
	if err != nil {
		return AudioStatus{Enabled: true, Note: "未检测到可用声卡"}
	}
	devs := m.scanAudioDevices()
	audioCacheMu.Lock()
	audioCacheDev = devs
	audioCacheAt = time.Now()
	audioDirty = false
	audioCacheMu.Unlock()

	m.mu.Lock()
	m.audio = AudioStatus{Enabled: true, Device: dev.Name, Devices: devs}
	m.mu.Unlock()
	return m.AudioStatusLocked()
}

// AudioStatusLocked 读当前快照（调用方不持锁，内部加锁）。
func (m *Manager) AudioStatusLocked() AudioStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.audio
}

// currentAudioNameLocked 取配置对应的设备名（找不到时回落到自动选择第一个）。
func (m *Manager) currentAudioNameLocked() string {
	if d, err := audio.Select(m.store.Get().AudioDevice); err == nil {
		return d.Name
	}
	return ""
}

// scanAudioDevices 枚举可选输出设备（供面板下拉框）。
func (m *Manager) scanAudioDevices() []AudioDevice {
	return m.scanAudioDevicesLocked()
}

// scanAudioDevicesLocked 与 scanAudioDevices 同（拆分以对齐原函数表）。
func (m *Manager) scanAudioDevicesLocked() []AudioDevice {
	devs, err := audio.List()
	if err != nil {
		return nil
	}
	out := make([]AudioDevice, 0, len(devs))
	for _, d := range devs {
		out = append(out, AudioDevice{Key: d.Key(), Name: d.Name, Kind: string(d.Kind)})
	}
	return out
}

// AudioDevices 返回可选音频输出设备列表。
func (m *Manager) AudioDevices() []AudioDevice {
	return m.scanAudioDevices()
}

// SetVolume 立即调整音量并落配置。
func (m *Manager) SetVolume(vol int) error {
	if !m.store.Get().AudioEnabled {
		return fmt.Errorf("声音输出已关闭，无法调整音量")
	}
	dev, err := audio.Select(m.store.Get().AudioDevice)
	if err != nil {
		return err
	}
	actual, err := audio.ApplyVolume(m.paths.AmixerBin(), dev.Card, "", vol)
	if err != nil {
		return err
	}
	// 配置落盘：面板保存时一并写入。
	m.store.Update(func(c *config.Config) error {
		c.AudioVolume = actual
		return nil
	})
	audioMarkDirty()
	m.log.Infof("音量已设为 %d%%", actual)
	return nil
}

// PlayTestSound 通过 CDP 在投屏页面放一段短蜂音（Web Audio）。
func (m *Manager) PlayTestSound() error {
	cl := m.cdp()
	if cl == nil {
		return fmt.Errorf("浏览器未连接，无法播放测试音")
	}
	// AudioContext 蜂音：440Hz 三短响，音量 0.5。
	// 部分环境 AudioContext 初始是 suspended，需要 resume 后才会出声
	// （Chromium 已加 --autoplay-policy=no-user-gesture-required，双保险）。
	script := `(function(){
  var AC = window.AudioContext || window.webkitAudioContext;
  if (!AC) { throw new Error('此浏览器不支持 Web Audio'); }
  var ctx = new AC();
  function play(){
    var t = ctx.currentTime;
    for (var i = 0; i < 3; i++) {
      var o = ctx.createOscillator();
      var g = ctx.createGain();
      o.type = 'sine';
      o.frequency.value = 440;
      g.gain.setValueAtTime(0.5, t + i*0.35);
      g.gain.setValueAtTime(0.0, t + i*0.35 + 0.25);
      o.connect(g); g.connect(ctx.destination);
      o.start(t + i*0.35);
      o.stop(t + i*0.35 + 0.3);
    }
    return 'beep scheduled';
  }
  if (ctx.state === 'suspended' && ctx.resume) {
    return ctx.resume().then(play).catch(play);
  }
  return play();
})()`
	if _, err := cl.Evaluate(script); err != nil {
		return err
	}
	return nil
}

// audioMarkDirty 标记音频缓存失效（音量刚改过，下次立即刷新）。
func audioMarkDirty() {
	audioCacheMu.Lock()
	audioDirty = true
	audioCacheMu.Unlock()
}

// since 返回 t 距现在过去的时长；t 为零值时返回 MaxInt64（视为未缓存）。
func since(t time.Time) time.Duration {
	if t.IsZero() {
		return time.Duration(1<<63 - 1)
	}
	return time.Since(t)
}
