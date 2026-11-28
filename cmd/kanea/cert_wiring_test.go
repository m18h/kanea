package main

import "testing"

// The certificate list and the manual renewal (PRD v1.116) are served by the
// certificate subsystem the agent already builds, handed to the API as one
// more field of a composite literal. Left out, both routes answer 503 on
// every node and `kanea cert` is a command that cannot work: the source-
// reading guard of registry_wiring_test.go, for the same reason.
func TestTheAgentHandsTheCertificatesToTheAPI(t *testing.T) {
	found, seen := literalFields(t, "agent.go", "api", "ServerConfig")
	if !seen {
		t.Fatal("no api.ServerConfig literal in agent.go; this test can no longer see what it guards")
	}
	if !found["Certs"] {
		t.Error("agent.go builds api.ServerConfig without Certs: " +
			"GET /v1/certs and POST /v1/certs/renew answer 503 on every node")
	}
}
