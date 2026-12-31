package executionprotocol

import "time"

const (
	LauncherPath  = "/coyote-execution/launcher"
	SocketPath    = "/coyote-execution-control/observer.sock"
	LocalGrant    = byte(1)
	LocalAck      = byte(2)
	MaxLocalFacts = 3
	DeliveryLimit = 30 * time.Second
)
