package config

import (
	"fmt"
	"os"
	"strings"

	"github.com/joho/godotenv"
)

// Env names read by the Slack app.
const (
	EnvSlackOAuthToken = "SLACK_OAUTH_TOKEN"
	EnvSlackChannels   = "SLACK_CHANNELS"
	EnvSlackAppToken   = "SLACK_APP_TOKEN"
)

// LoadEnvFile copies KEY=VALUE pairs from path into the process environment.
// A key already set in the environment keeps its value: the environment wins
// over the file, as in the relayer (relayer/cmd/envfile.go).
func LoadEnvFile(path string) error {
	values, err := godotenv.Read(path)
	if err != nil {
		return fmt.Errorf("read env file %s: %w", path, err)
	}
	for key, value := range values {
		if _, set := os.LookupEnv(key); set {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("set %s from env file: %w", key, err)
		}
	}
	return nil
}

// Slack is the Slack app's settings from the environment.
type Slack struct {
	Token    string
	Channels []string
	// AppToken is the app-level token (xapp-...) that opens the Socket Mode
	// connection for mention replies. Optional.
	AppToken string
}

// SlackFromEnv reads the Slack app settings. Token and channels are required
// when Slack is on; the app token is optional.
func SlackFromEnv() (Slack, error) {
	s := Slack{
		Token:    strings.TrimSpace(os.Getenv(EnvSlackOAuthToken)),
		AppToken: strings.TrimSpace(os.Getenv(EnvSlackAppToken)),
	}
	for _, ch := range strings.Split(os.Getenv(EnvSlackChannels), ",") {
		if ch = strings.TrimSpace(ch); ch != "" {
			s.Channels = append(s.Channels, ch)
		}
	}
	var missing []string
	if s.Token == "" {
		missing = append(missing, EnvSlackOAuthToken)
	}
	if len(s.Channels) == 0 {
		missing = append(missing, EnvSlackChannels)
	}
	if len(missing) > 0 {
		return Slack{}, fmt.Errorf("notify.slack is on but %s is not set (pass --env-file or export it)", strings.Join(missing, " and "))
	}
	if s.AppToken != "" && !strings.HasPrefix(s.AppToken, "xapp-") {
		return Slack{}, fmt.Errorf("%s must be an app-level token (xapp-...), not a bot or user token", EnvSlackAppToken)
	}
	return s, nil
}
