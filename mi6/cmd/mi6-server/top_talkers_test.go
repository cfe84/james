package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"james/mi6/pkg/protocol"
	"james/mi6/pkg/session"
	"james/mi6/pkg/transport"
)

func TestTopTalkerWindows(t *testing.T) {
	talkers := &topTalkers{active: make(map[string]*relayTalker)}
	for _, id := range []string{"a", "b", "c"} {
		talker := talkers.add(id, "room")
		for range 5 {
			talker.in.add(1)
		}
	}
	talkers.add("large-sender", "room").in.add(500)
	talkers.add("recipient", "room").out.add(100)
	talkers.add("disconnected", "room").in.add(1000)
	talkers.remove("disconnected")

	got := busiestTalkers(talkers.sample())
	want := []talkerWindow{
		{clientID: "a", sessionID: "room", inFrames: 5, inBytes: 5},
		{clientID: "b", sessionID: "room", inFrames: 5, inBytes: 5},
		{clientID: "c", sessionID: "room", inFrames: 5, inBytes: 5},
		{clientID: "large-sender", sessionID: "room", inFrames: 1, inBytes: 500},
		{clientID: "recipient", sessionID: "room", outFrames: 1, outBytes: 100},
	}
	if len(got) != len(want) {
		t.Fatalf("busiest connections = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("busiest connections = %+v, want %+v", got, want)
		}
	}
	if got := talkers.sample(); len(got) != 0 {
		t.Fatalf("previous window carried over: %+v", got)
	}
}

func TestRelayDisconnectRemovesTalker(t *testing.T) {
	newKey := func() (ed25519.PrivateKey, ssh.PublicKey) {
		t.Helper()
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		sshPub, err := ssh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return key, sshPub
	}
	serverKey, serverPub := newKey()
	clientKey, clientPub := newKey()
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	if err := client.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	manager := session.NewManager()
	talkers := &topTalkers{active: make(map[string]*relayTalker)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleConnection(context.Background(), server, serverKey, serverPub,
			func() []ssh.PublicKey { return []ssh.PublicKey{clientPub} },
			nil, "", nil, manager, nil, talkers)
	}()
	conn, err := transport.ClientHandshake(transport.ClientHandshakeParams{
		Conn: client, Signer: clientKey, PubKey: clientPub, ServerFingerprint: ssh.FingerprintSHA256(serverPub),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Send(&protocol.Message{Type: protocol.MsgJoinSession, Payload: []byte("room")}); err != nil {
		t.Fatal(err)
	}
	if msg, err := conn.Receive(); err != nil || msg.Type != protocol.MsgJoinSessionOK {
		t.Fatalf("join response: %+v, %v", msg, err)
	}
	peer := manager.Join("room")
	defer manager.Leave("room", peer.ID)
	payload := []byte("hello")
	if err := conn.Send(&protocol.Message{Type: protocol.MsgData, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-peer.WriteCh:
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not forward data to the peer")
	}
	if got := talkers.sample(); len(got) != 1 || got[0].inFrames != 1 || got[0].inBytes != uint64(len(payload)) {
		t.Fatalf("inbound data was not counted: %+v", got)
	}
	conn.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("relay kept the disconnected client registered")
	}
	if len(talkers.active) != 0 || manager.ClientCount("room") != 1 {
		t.Fatal("disconnected client remained registered")
	}
}
