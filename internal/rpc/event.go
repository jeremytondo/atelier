package rpc

import (
	"encoding/json"
	"time"
)

// SlowConsumerReason identifies a recoverable overflow among policy closes.
const SlowConsumerReason = "events overflowed: the client isn't reading them fast enough"

// Event is the params of the "event" notification a server sends a /ws
// subscriber for each event that matches one of its subscriptions.
type Event struct {
	SubscriptionID string          `json:"subscription_id" doc:"The subscription the event matched."`
	Topic          string          `json:"topic" doc:"The event's topic, such as job.event."`
	Seq            uint64          `json:"seq" doc:"1 for a subscription's first event, then one more for each; a gap means events were missed."`
	Time           time.Time       `json:"time" doc:"When the event was published."`
	Data           json.RawMessage `json:"data" doc:"The event's payload, whose shape depends on the topic."`
}

// EventMethod is the method name of the notification that carries an Event.
const EventMethod = "event"

// EventNotification is the JSON-RPC notification that carries an Event.
type EventNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  Event  `json:"params"`
}
