package plugin

import "crypto/rand"

// randSource gives plugins cryptographic randomness (signers need nonces).
type randSource struct{}

func (randSource) Read(p []byte) (int, error) { return rand.Read(p) }
