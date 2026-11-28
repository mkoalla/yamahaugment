package settings

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
	"yamaclient/lib/channel"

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
}
type DriverConfig struct {
	PortName   string   `toml:"port-name"` // direct: out port name (substring match)
	Audio      string   `toml:"audio-driver"`
	MIDI       string   `toml:"midi-driver"`
	SoundFonts []string `toml:"sound-fonts"`

	// pacing for devices slower than the stream (see channel.PacedOut)
	MaxBytesPerSec uint   `toml:"max-bytes-per-sec"` // 0 = unlimited
	Overload       string `toml:"overload"`          // wait (default) | drop | warn
	MaxBacklogMs   *uint  `toml:"max-backlog-ms"`    // default 20
}

const defaultMaxBacklog = 20 * time.Millisecond

func (dc DriverConfig) Pace() (channel.PaceConfig, error) {
	mode, err := channel.ParseOverload(dc.Overload)
	if err != nil {
		return channel.PaceConfig{}, fmt.Errorf("%w: driver.overload: %w", ErrConfigValidation, err)
	}
	backlog := defaultMaxBacklog
	if dc.MaxBacklogMs != nil {
		backlog = time.Duration(*dc.MaxBacklogMs) * time.Millisecond
	}
	return channel.PaceConfig{BytesPerSec: dc.MaxBytesPerSec, MaxBacklog: backlog, Overload: mode}, nil
}

type NodeConfig struct {
	Port      uint `toml:"port"`
	QueueSize uint `toml:"queue-size"`
	SongCache uint `toml:"song-cache"`
}
type LimitsConfig struct {
	BodyPreferKB       uint `toml:"body-prefer-kb"`
	CacheExpirySeconds uint `toml:"cache-expiry-sec"`
}
type HttpConfig struct {
	NodeConfig `toml:"node"`
	Limits     LimitsConfig `toml:"limits"`
}
type Config struct {
	Main       MainConfig   `toml:"main"`
	Driver     DriverConfig `toml:"driver"`
	HttpConfig HttpConfig   `toml:"http"`
}

// starts the runtime (if any) and waits for its out port; call stop() on shutdown
func (c *Config) LaunchDriverRuntime() (out drivers.Out, stop func() error, err error) {
	dc := c.Driver
	var cmd *exec.Cmd
	var port string
	switch c.Main.Runtime {
	case Direct:
		if dc.PortName == "" {
			return nil, nil, fmt.Errorf("%w: runtime %q requires driver.port", ErrConfigValidation, Direct)
		}
		// wait anyway: the device may be switched on after we start
		if out, err = awaitOutPort(dc.PortName, nil); err != nil {
			return nil, nil, err
		}
		return out, func() error { return nil }, nil
	case FluidSynth:
		port = "fluidsynth"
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
	if conf.HttpConfig.QueueSize == 0 || conf.HttpConfig.SongCache == 0 {
		return md, fmt.Errorf("%w: queue and cache must be at least 1", ErrConfigValidation)
	}
	if _, err := conf.Driver.Pace(); err != nil {
		return md, err
	}
	return md, nil
}
