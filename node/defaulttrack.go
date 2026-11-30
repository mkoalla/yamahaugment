package main

import (
	"errors"
	"log"
	"yamanode/lib"
	"yamanode/lib/channel"
)

// plays [main] default-track directly, bypassing the node.
// kept from before the HTTP node existed

func (a *app) NewPlayer(content *channel.Content) (*channel.Channel, error) {
	file := a.config.Main.DefaultTrack

	if content == nil {
		content = &channel.Content{Name: file, Source: lib.ContentFile, Data: file}
	} else if file == "" {
		return nil, errors.New("no file provided")
	}
	player := channel.New(a.out)
	if err := player.Load(*content, true); err != nil {
		return nil, err
	}
	return player, nil
}

func (a *app) RunDefaultTrack() error {
	player, err := a.NewPlayer(nil)
	if err != nil {
		return err
	}

	log.Printf("DRIVER: %s", a.config.Main.Runtime)
	log.Printf("Now Playing: %s", a.config.Main.DefaultTrack)
	start, err := player.GetPlayer()
	if err != nil {
		return err
	}
	go start() //nolint
	return player.Await()
}
