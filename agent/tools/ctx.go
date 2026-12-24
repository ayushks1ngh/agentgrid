package tools

import "context"

type agentKey struct{}

// WithAgent records which agent a tool call is for. The server sets it from the
// authenticated identity, never from anything the model wrote.
func WithAgent(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, agentKey{}, id)
}

// AgentFrom returns the calling agent's id, or "" if there is none.
func AgentFrom(ctx context.Context) string {
	id, _ := ctx.Value(agentKey{}).(string)
	return id
}

type fingerprintKey struct{}

// WithFingerprint records the calling agent's configuration fingerprint. The
// server sets it from its own configuration, never from anything the model wrote.
func WithFingerprint(ctx context.Context, fp string) context.Context {
	return context.WithValue(ctx, fingerprintKey{}, fp)
}

// FingerprintFrom returns the calling agent's configuration fingerprint, or "".
func FingerprintFrom(ctx context.Context) string {
	fp, _ := ctx.Value(fingerprintKey{}).(string)
	return fp
}
