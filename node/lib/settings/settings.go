package settings

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
	"yamanode/lib/channel"
	"yamanode/lib/recorder"

	"github.com/BurntSushi/toml"
	"gitlab.com/gomidi/midi/v2"
	"gitlab.com/gomidi/midi/v2/drivers"
)

type Runtime = string

const (
	FluidSynth = "fluidsynth"
	Direct     = "direct" // no runtime: send straight to a hardware port
)

const (
	runtimePortTimeout = 5 * time.Second
	runtimeStopTimeout = 2 * time.Second
)

var (
	ErrConfigValidation = errors.New("bad config")
	ErrUnknownRuntime   = errors.New("unknown runtime")
	ErrLoadingRuntime   = errors.New("while loading runtime")
)

type MainConfig struct {
	Runtime      Runtime `toml:"runtime"`
	DefaultTrack string  `toml:"default-track"`
	AutoRestart  bool    `toml:"autorestart"` // restart once a lost (or never found) out port is back
}
type DriverConfig struct {
	PortName   string   `toml:"port-name"`    // direct: out port name (substring match)
	InPortName string   `toml:"in-port-name"` // recording input (substring match); empty = recording off
	Audio      string   `toml:"audio-driver"`
	MIDI       string   `toml:"midi-driver"`
	SoundFonts []string `toml:"sound-fonts"`

	// what the connected instrument needs (see channel.Device)
	Buffer BufferConfig `toml:"buffer"`
	Reset  ResetConfig  `toml:"reset"`
}

// [driver.buffer]: pacing for a device slower than the stream
type BufferConfig struct {
	MaxBytesPerSec uint   `toml:"max-bytes-per-sec"` // 0 = unlimited
	Overload       string `toml:"overload"`          // wait (default) | drop | warn
	MaxBacklogMs   *uint  `toml:"max-backlog-ms"`    // default 20
}

// [driver.reset]: device state between songs
type ResetConfig struct {
	Reset         string `toml:"reset"`           // gm (default) | none: sent before each song
	ResetSettleMs *uint  `toml:"reset-settle-ms"` // default 100
	BankSelect    string `toml:"bank-select"`     // standard (default) | keep | strip
}

const (
	defaultMaxBacklog  = 20 * time.Millisecond
	defaultResetSettle = 100 * time.Millisecond
)

func ms(v *uint, def time.Duration) time.Duration {
	if v == nil {
		return def
	}
	return time.Duration(*v) * time.Millisecond
}

func (dc DriverConfig) Device() (channel.DeviceConfig, error) {
	buf, rst := dc.Buffer, dc.Reset
	mode, err := channel.ParseOverload(buf.Overload)
	if err != nil {
		return channel.DeviceConfig{}, fmt.Errorf("%w: driver.buffer.overload: %w", ErrConfigValidation, err)
	}
	reset, err := channel.ParseReset(rst.Reset)
	if err != nil {
		return channel.DeviceConfig{}, fmt.Errorf("%w: driver.reset.reset: %w", ErrConfigValidation, err)
	}
	banks, err := channel.ParseBankPolicy(rst.BankSelect)
	if err != nil {
		return channel.DeviceConfig{}, fmt.Errorf("%w: driver.reset.bank-select: %w", ErrConfigValidation, err)
	}
	return channel.DeviceConfig{
		Pace:        channel.PaceConfig{BytesPerSec: buf.MaxBytesPerSec, MaxBacklog: ms(buf.MaxBacklogMs, defaultMaxBacklog), Overload: mode},
		Reset:       reset,
		ResetSettle: ms(rst.ResetSettleMs, defaultResetSettle),
		Banks:       banks,
	}, nil
}

type NodeConfig struct {
	Port      uint `toml:"port"`
	QueueSize uint `toml:"queue-size"`
	SongCache uint `toml:"song-cache"`
}
type LimitsConfig struct {
	BodyPreferKB       uint `toml:"body-prefer-kb"`
	UploadKBMax        uint `toml:"upload-kb-max"` // POST /files/new; default 3072
	CacheExpirySeconds uint `toml:"cache-expiry-sec"`
}

const defaultUploadKBMax = 3072

type HttpConfig struct {
	NodeConfig `toml:"node"`
	Limits     LimitsConfig `toml:"limits"`
}
type Config struct {
	Main       MainConfig       `toml:"main"`
	MidiDevice MidiDeviceConfig `toml:"midi-device"`
	Driver     DriverConfig     `toml:"driver"`
	HttpConfig HttpConfig       `toml:"http"`
}

// [midi-device]: how the node treats the instrument's signals
type MidiDeviceConfig struct {
	Output    MidiOutputConfig    `toml:"output"`
	Recording MidiRecordingConfig `toml:"recording"`
}

// [midi-device.output]
type MidiOutputConfig struct {
	VolumeNormalize    *uint  `toml:"volume-normalize"`    // 0-127 velocity ceiling, scaled live; default 127 (untouched)
	RecordingNormalize *uint  `toml:"recording-normalize"` // the same for recordings; default 127
	TargetMedianRange  []uint `toml:"target-median-range"` // [min, max]: songs whose median velocity is outside scale to the bound; default [0, 127] (off)
	ChannelVolumeMax   *uint  `toml:"channel-volume-max"`  // CC 7 ceiling; default 127 (off)
}

func velocityOr127(v *uint) uint8 {
	if v == nil {
		return 127
	}
	return uint8(*v)
}

func (o MidiOutputConfig) MaxVelocity() uint8          { return velocityOr127(o.VolumeNormalize) }
func (o MidiOutputConfig) MaxRecordingVelocity() uint8 { return velocityOr127(o.RecordingNormalize) }
func (o MidiOutputConfig) MaxChannelVolume() uint8     { return velocityOr127(o.ChannelVolumeMax) }

// [0, 127] (off) when unset; Decode has validated it otherwise
func (o MidiOutputConfig) TargetMedian() (lo, hi uint8) {
	if len(o.TargetMedianRange) != 2 {
		return 0, 127
	}
	return uint8(o.TargetMedianRange[0]), uint8(o.TargetMedianRange[1])
}

// [midi-device.recording]: a missing key keeps recorder.Options' default
type MidiRecordingConfig struct {
	EndsPaddingMs   *uint `toml:"ends-padding-ms"`    // max silence kept at each end; default 1000; 0 = none
	StopOnSilenceMs *uint `toml:"stop-on-silence-ms"` // auto-stop after this much silence; default 60000; 0 = never
}

func (rc MidiRecordingConfig) RecorderOptions() recorder.Options {
	ms := func(v *uint) time.Duration { // nil -> 0 (default); 0 -> Off
		switch {
		case v == nil:
			return 0
		case *v == 0:
			return recorder.Off
		}
		return time.Duration(*v) * time.Millisecond
	}
	return recorder.Options{Pad: ms(rc.EndsPaddingMs), MaxSilence: ms(rc.StopOnSilenceMs)}
}

// starts the runtime (if any) and waits for its out port; call stop() on shutdown
func (c *Config) LaunchDriverRuntime() (out drivers.Out, stop func() error, err error) {
	dc := c.Driver
	var cmd *exec.Cmd
	var port string
	switch c.Main.Runtime {
	case Direct:
		if dc.PortName == "" {
			return nil, nil, fmt.Errorf("%w: runtime %q requires driver.port-name", ErrConfigValidation, Direct)
		}
		// wait anyway: the device may be switched on after we start
		if out, err = awaitOutPort(dc.PortName, nil); err != nil {
			return nil, nil, err
		}
		return out, func() error { return nil }, nil
	case FluidSynth:
		port = c.OutPortName()
		args := append(
			[]string{"-q", "-p", port, "-a", dc.Audio, "-m", dc.MIDI},
			dc.SoundFonts...,
		)
		cmd = exec.Command("fluidsynth", args...)
	default:
		return nil, nil, ErrUnknownRuntime
	}
	cmd.Stderr = os.Stderr
	// fluidsynth's shell quits on stdin EOF (and with -i it has nothing to wait on),
	// so hold stdin open for its lifetime; closing it is a graceful shutdown
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrLoadingRuntime, err)
	}
	if err := cmd.Start(); err != nil { // Start, not Run: the runtime is long-lived
		return nil, nil, fmt.Errorf("%w: %w", ErrLoadingRuntime, err)
	}

	// reap as soon as it exits, so it never lingers as a zombie
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	stop = sync.OnceValue(func() error {
		_ = stdin.Close()
		select {
		case err := <-exited:
			return err
		case <-time.After(runtimeStopTimeout):
			_ = cmd.Process.Kill()
			return <-exited
		}
	})

	if out, err = awaitOutPort(port, exited); err != nil {
		_ = stop()
		return nil, nil, err
	}
	return out, stop, nil
}

// ports register asynchronously; exited (nil if no process) quits early
func awaitOutPort(name string, exited <-chan error) (drivers.Out, error) {
	deadline := time.Now().Add(runtimePortTimeout)
	for {
		out, err := midi.FindOutPort(name)
		if err == nil {
			return out, nil
		}
		select {
		case werr := <-exited:
			return nil, fmt.Errorf("%w: exited before opening port: %v", ErrLoadingRuntime, werr)
		default:
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: no out port %q: %w", ErrLoadingRuntime, name, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func Decode(path string, conf *Config) (toml.MetaData, error) {
	// in case validation code is added
	md, err := toml.DecodeFile(path, &conf)
	if err != nil {
		return md, fmt.Errorf("%w: %w", ErrConfigValidation, err)
	}
	// unknown keys would otherwise silently fall back to defaults (e.g. a
	// [driver] key that belongs under [driver.buffer])
	for _, k := range md.Undecoded() {
		log.Printf("settings: %s: ignoring unknown key %q", path, k.String())
	}
	if conf.HttpConfig.Limits.UploadKBMax == 0 {
		conf.HttpConfig.Limits.UploadKBMax = defaultUploadKBMax
	}
	if conf.HttpConfig.QueueSize == 0 || conf.HttpConfig.SongCache == 0 {
		return md, fmt.Errorf("%w: queue and cache must be at least 1", ErrConfigValidation)
	}
	if _, err := conf.Driver.Device(); err != nil {
		return md, err
	}
	for key, v := range map[string]*uint{
		"volume-normalize":    conf.MidiDevice.Output.VolumeNormalize,
		"recording-normalize": conf.MidiDevice.Output.RecordingNormalize,
		"channel-volume-max":  conf.MidiDevice.Output.ChannelVolumeMax,
	} {
		if v != nil && *v > 127 {
			return md, fmt.Errorf("%w: midi-device.output.%s: %d is outside 0-127", ErrConfigValidation, key, *v)
		}
	}
	if r := conf.MidiDevice.Output.TargetMedianRange; r != nil {
		if len(r) != 2 || r[0] > r[1] || r[1] == 0 || r[1] > 127 {
			return md, fmt.Errorf("%w: midi-device.output.target-median-range: %v must be [min, max] with 0 <= min <= max <= 127 and max >= 1", ErrConfigValidation, r)
		}
	}
	return md, nil
}

// the substring the out port is found by: driver.port-name, or the name the
// fluidsynth runtime registers its port under
func (c *Config) OutPortName() string {
	if c.Main.Runtime == FluidSynth {
		return "fluidsynth"
	}
	return c.Driver.PortName
}

// nil, nil when no input is configured (recording off)
func (c *Config) FindInPort() (drivers.In, error) {
	if c.Driver.InPortName == "" {
		return nil, nil
	}
	in, err := midi.FindInPort(c.Driver.InPortName)
	if err != nil {
		return nil, fmt.Errorf("%w: no in port %q: %w", ErrLoadingRuntime, c.Driver.InPortName, err)
	}
	return in, nil
}

// programs.toml: top-level "<GM program>" = <replacement>, both 0-127; -1 keeps
// the file's choice (same as leaving it out). A missing file means no remaps
func LoadPrograms(path string) (map[uint8]uint8, error) {
	var raw map[string]int
	if _, err := toml.DecodeFile(path, &raw); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: %s: %w", ErrConfigValidation, path, err)
	}
	out := map[uint8]uint8{}
	for k, v := range raw {
		from, err := strconv.Atoi(k)
		if err != nil || from < 0 || from > 127 {
			return nil, fmt.Errorf("%w: %s: key %q is not a program number 0-127", ErrConfigValidation, path, k)
		}
		switch {
		case v == -1:
			continue
		case v < 0 || v > 127:
			return nil, fmt.Errorf("%w: %s: %d = %d: replacement must be 0-127, or -1 to keep", ErrConfigValidation, path, from, v)
		case v != from:
			out[uint8(from)] = uint8(v)
		}
	}
	return out, nil
}

// everything channel.NewDevice needs: [driver.*], [midi-device.output] and the
// instrument overrides file (see LoadPrograms)
func (c *Config) DeviceConfig(programsPath string) (channel.DeviceConfig, error) {
	dev, err := c.Driver.Device()
	if err != nil {
		return channel.DeviceConfig{}, err
	}
	o := c.MidiDevice.Output
	dev.MaxVelocity = o.MaxVelocity()
	dev.MaxRecordingVelocity = o.MaxRecordingVelocity()
	dev.TargetMedianMin, dev.TargetMedianMax = o.TargetMedian()
	dev.MaxChannelVolume = o.MaxChannelVolume()
	if dev.Programs, err = LoadPrograms(programsPath); err != nil {
		return channel.DeviceConfig{}, err
	}
	return dev, nil
}
