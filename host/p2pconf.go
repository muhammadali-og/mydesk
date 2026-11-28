package main

// Free public infrastructure used for serverless (peer-to-peer) mode.
// Users can override both lists in the control window / config.

var defaultBrokers = []string{
	"wss://broker.emqx.io:8084/mqtt",
	"wss://broker.hivemq.com:8884/mqtt",
	"wss://test.mosquitto.org:8081/mqtt",
}

var defaultICEServers = []string{
	"stun:stun.l.google.com:19302",
	"stun:stun.cloudflare.com:3478",
	"stun:stun1.l.google.com:19302",
}
