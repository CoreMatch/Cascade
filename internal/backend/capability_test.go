package backend

import "testing"

func TestHostedClientInheritsManagerPlayerNavigation(t *testing.T) {
	manager := &Client{}
	manager.playerNavigation.Store(true)
	child := &Client{}
	child.InheritHostedPlayerNavigation(manager)
	if !child.SupportsPlayerNavigation() {
		t.Fatal("hosted child lost the manager's negotiated navigation capability")
	}
	older := &Client{}
	child = &Client{}
	child.InheritHostedPlayerNavigation(older)
	if child.SupportsPlayerNavigation() {
		t.Fatal("older manager granted an unnegotiated child capability")
	}
}
