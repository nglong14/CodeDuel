package bus

// Hooks for bus_test, which drives the submission relay against a real broker.
var JetStreamIntegration = jetStreamIntegration

func (b *JetStream) StreamName(name string) string { return b.stream(name) }
