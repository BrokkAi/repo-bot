// Command repo-bot serves the bot over the bot contract's network API. It takes
// its bearer token, data root and listen address from the environment; see
// internal/botapi/botserver.
package main

import (
	"github.com/BrokkAi/repo-bot/internal/botapi/botserver"
	repobot "github.com/BrokkAi/repo-bot/internal/repobot"
)

var version = "dev"

func main() { botserver.Main(version, repobot.Worker) }
