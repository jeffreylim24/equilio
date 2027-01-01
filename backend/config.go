package main

import (
	"errors"
	"fmt"
)

const defaultPort = "8080"

// config is what the server reads from its environment.
type config struct {
	databaseURL string
	port        string
	// devMode allows webhook URLs that are http or private addresses, such as this machine.
	devMode bool
}

// loadConfig reads the environment through getenv, which is os.Getenv outside tests.
func loadConfig(getenv func(string) string) (config, error) {
	cfg := config{databaseURL: getenv("DATABASE_URL"), port: getenv("PORT")}
	if cfg.databaseURL == "" {
		return config{}, errors.New("DATABASE_URL is required")
	}
	if cfg.port == "" {
		cfg.port = defaultPort
	}
	// Only the exact word: guessing what "True" or "1" meant could switch the protection off.
	switch value := getenv("DEV_MODE"); value {
	case "":
	case "true":
		cfg.devMode = true
	default:
		return config{}, fmt.Errorf("DEV_MODE is %q: set it to true, or leave it unset", value)
	}
	return cfg, nil
}
