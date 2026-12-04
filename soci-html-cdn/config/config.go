package config

import (
	"encoding/json"
	"fmt"
	"io/ioutil"
	"os"
)

// Config structure for server
type Config struct {
	Port    string `json:"port"`
	APIHost string `json:"api_host"`
	// PublicBase is the origin this CDN is reachable on, used to build the
	// urls the publish API reports back to agents.
	PublicBase string `json:"public_base"`
}

var Settings Config

func checkFileExists(source string, destination string) error {
	if _, err := os.Stat(destination); os.IsNotExist(err) {
		fmt.Println("No config detected. Setting sensible defaults for local development...")

		input, err := ioutil.ReadFile(source)
		if err != nil {
			return fmt.Errorf("source %s: %v", source, err)
		}

		if err = ioutil.WriteFile(destination, input, 0644); err != nil {
			return err
		}
	}

	return nil
}

// ParseJSONFile the config file
func ParseJSONFile(filename string, c *Config) error {
	source := filename + ".example"
	if err := checkFileExists(source, filename); err != nil {
		return err
	}

	data, err := ioutil.ReadFile(filename)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, c)
}

// Validate the config value
func (c *Config) Validate() error {
	if c.APIHost == "" {
		c.APIHost = "https://api.non.io"
	}
	if base := os.Getenv("HTML_CDN_PUBLIC_BASE"); base != "" {
		c.PublicBase = base
	}
	if c.PublicBase == "" {
		c.PublicBase = "https://html.non.io"
	}

	return nil
}
