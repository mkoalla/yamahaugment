package main

import (
	"errors"
	"fmt"
	"log"
	compiled_drv "yamanode/drivers"
	"yamanode/lib"
	"yamanode/lib/channel"
	"yamanode/lib/node"
	"yamanode/lib/settings"

	"gitlab.com/gomidi/midi/v2"

	"gitlab.com/gomidi/midi/v2/drivers"
)

var config settings.Config
var driver *drivers.Out
var input drivers.In // nil: recording off
var stopRuntime func() error

func init() {
	printPorts()
	log.Println("Load Settings")
	if _, err := settings.Decode("settings.toml", &config); err != nil {
		log.Fatal(err)
	}
	log.Printf("Load Runtime (midi driver: %s)", compiled_drv.MIDI)
	out, stop, err := config.LaunchDriverRuntime()
	if err != nil {
		log.Fatal(err)
	}
	stopRuntime = stop
	dev, _ := config.Driver.Device() // validated by Decode
	dev.MaxVelocity = config.MidiDevice.Output.MaxVelocity()
	dev.MaxRecordingVelocity = config.MidiDevice.Output.MaxRecordingVelocity()
	log.Printf("MIDI device: %s", dev)
	out = channel.NewDevice(out, dev)
	driver = &out
	if input, err = config.FindInPort(); err != nil {
		log.Printf("recording unavailable: %v", err) // the node still plays
	} else if input != nil {
		log.Printf("recording from %q", input)
	}
	log.Println("Ready")
}

func NewPlayer(content *channel.Content) (*channel.Channel, error) {
	file := config.Main.DefaultTrack

	if content == nil {
		content = &channel.Content{Name: file, Source: lib.ContentFile, Data: file}
	} else if file == "" {
		return nil, errors.New("no file provided")
	}
	player := channel.New(driver)
	if err := player.Load(*content, true); err != nil {
		return nil, err
	}
	return player, nil
}

func printPorts() {
	fmt.Println(midi.GetOutPorts())
}
func RunDefaultTrack() error {
	player, err := NewPlayer(nil)
	if err != nil {
		return err
	}

	log.Printf("DRIVER: %s", config.Main.Runtime)
	log.Printf("Now Playing: %s", config.Main.DefaultTrack)
	start, err := player.GetPlayer()
	if err != nil {
		return err
	}
	go start() //nolint
	return player.Await()
}

func main() {
	defer midi.CloseDriver()
	defer stopRuntime() //nolint

	recOpts := config.MidiDevice.Recording.RecorderOptions()
	node, err := node.New(driver, input, recOpts, config.HttpConfig)
	if err != nil {
		log.Fatal(err)
	}
	node.Start()
}
