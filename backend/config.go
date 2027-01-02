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
	// clientIPHeader is the header in which the proxy in front of us puts the client's address, or "".
	clientIPHeader string
}

// loadConfig reads the environment through getenv, which is os.Getenv outside tests.
func loadConfig(getenv func(string) string) (config, error) {
	cfg := config{databaseURL: getenv("DATABASE_URL"), port: getenv("PORT"), clientIPHeader: getenv("CLIENT_IP_HEADER")}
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
