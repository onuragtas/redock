package tunnel_server

// FeatureEnabled is the kill switch for the whole tunnel feature (server daemon,
// agents and every /api/v1/tunnel/* endpoint).
//
// Disabled on 2026-11-22 after the tunnel account credential leaked in the
// GitHub account compromise. Re-enabled on 2026-12-19 once the tunnel was
// hardened: registrations need admin approval, tokens are scoped to their
// principal, the server never opens tunnels itself, and agents enroll with a
// one-time code. Set back to false to switch everything off again.
const FeatureEnabled = true
