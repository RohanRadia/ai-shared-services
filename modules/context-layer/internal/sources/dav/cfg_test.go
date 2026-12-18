package dav_test

import "github.com/example-org/ai-context-layer/internal/config"

func configFor(url string) config.Config {
	return config.Config{CardDAVURL: url, CalDAVURL: url}
}
