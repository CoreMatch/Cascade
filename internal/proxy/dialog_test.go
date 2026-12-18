package proxy

import "testing"

func TestDialogIDsIsolateProxyStagesAndBackend(t *testing.T) {
	var stage dialogState
	backend := stage.open(false, 5)
	login := stage.open(true, 0)
	if _, _, ok := stage.consume(backend); ok {
		t.Fatal("replaced backend prompt was accepted during login")
	}
	if proxy, _, ok := stage.consume(login); !ok || !proxy {
		t.Fatal("login reply did not select the proxy")
	}
	password := stage.open(true, 0)
	if _, _, ok := stage.consume(login); ok {
		t.Fatal("delayed login reply was accepted for password")
	}
	if _, _, ok := stage.consume(password); !ok {
		t.Fatal("password reply was refused")
	}
	next := stage.open(false, 5)
	if proxy, id, ok := stage.consume(next); !ok || proxy || id != 5 {
		t.Fatal("backend reply did not recover the original prompt ID")
	}
	if _, _, ok := stage.consume(next); ok {
		t.Fatal("duplicate backend reply was accepted")
	}
}
