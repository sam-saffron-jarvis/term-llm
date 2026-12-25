package linkeddevices_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/turn/v5"
	"github.com/pion/webrtc/v4"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/linkeddevices/testdevice"
	"github.com/term-llm/term-llm/internal/peer"
	"github.com/term-llm/term-llm/internal/peerbroker"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type countedTURNPacketConn struct {
	net.PacketConn
	in  atomic.Uint64
	out atomic.Uint64
}

func (c *countedTURNPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.PacketConn.ReadFrom(p)
	c.in.Add(uint64(n))
	return n, addr, err
}

func (c *countedTURNPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	n, err := c.PacketConn.WriteTo(p, addr)
	c.out.Add(uint64(n))
	return n, err
}

func startLinkedDevicesTestTURN(t *testing.T) (peerbroker.ConfiguredICEServer, *countedTURNPacketConn) {
	t.Helper()
	packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	must.NoErr(t, err)
	counted := &countedTURNPacketConn{PacketConn: packetConn}
	secret := make([]byte, 16)
	must.NoErr(t, must.ErrOf(rand.Read(secret)))
	const realm, username = "linked-devices-test.invalid", "linked-device"
	password := hex.EncodeToString(secret)
	authKey := turn.GenerateAuthKey(username, realm, password)
	server, err := turn.NewServer(turn.ServerConfig{
		Realm: realm,
		AuthHandler: func(attributes *turn.RequestAttributes) (string, []byte, bool) {
			if attributes.Username != username {
				return "", nil, false
			}
			return username, authKey, true
		},
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn: counted,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{
				RelayAddress: net.ParseIP("127.0.0.1"),
				Address:      "127.0.0.1",
			},
		}},
	})
	must.NoErr(t, err)
	t.Cleanup(func() { _ = server.Close() })
	return peerbroker.ConfiguredICEServer{
		URLs:             []string{fmt.Sprintf("turn:%s?transport=udp", packetConn.LocalAddr())},
		CredentialSource: peerbroker.CredentialSourceStatic,
		Username:         username,
		Credential:       password,
	}, counted
}

func linkedDevicesLoopbackEndpoint() peer.EndpointConfig {
	settings := &webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetInterfaceFilter(func(name string) bool { return name == "lo" || name == "lo0" })
	settings.SetHostAcceptanceMinWait(time.Millisecond)
	settings.SetSrflxAcceptanceMinWait(time.Millisecond)
	settings.SetPrflxAcceptanceMinWait(time.Millisecond)
	settings.SetRelayAcceptanceMinWait(time.Millisecond)
	settings.SetDTLSRetransmissionInterval(10 * time.Millisecond)
	return peer.EndpointConfig{SettingEngine: settings}
}

func linkedDevicesRelayEndpoint() peer.EndpointConfig {
	cfg := linkedDevicesLoopbackEndpoint()
	cfg.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	return cfg
}

func TestConfiguredStaticTURNRelaysBothPeersAndActualBytes(t *testing.T) {
	t.Parallel()
	turnServer, turnConn := startLinkedDevicesTestTURN(t)
	policy := peerbroker.NewHostICEConfig([]peerbroker.ConfiguredICEServer{turnServer})
	brokerHandler, err := peerbroker.NewHandler(peerbroker.Config{})
	must.NoErr(t, err)
	broker := httptest.NewServer(brokerHandler)
	defer broker.Close()
	defer brokerHandler.Close()

	payload := bytes.Repeat([]byte("linked-device-relay-bytes-"), 18<<10)
	runtime, err := linkeddevices.New(linkeddevices.Options{
		DataDir: t.TempDir(), Target: "relay-policy", StoreInstanceID: "relay-policy-store", BasePath: "/",
		Authenticated: true, BrokerURL: broker.URL, ICEPolicy: &policy, Endpoint: linkedDevicesRelayEndpoint(),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/v1/sessions" {
				http.NotFound(w, request)
				return
			}
			_, _ = w.Write(payload)
		}),
	})
	must.NoErr(t, err)
	defer runtime.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sas := make(chan string, 1)
	device, err := testdevice.New(testdevice.Config{
		DeviceName: "Relay device", StatePath: t.TempDir() + "/device.json", Endpoint: linkedDevicesRelayEndpoint(),
		OnSAS: func(code string) { sas <- code },
	})
	must.NoErr(t, err)
	pairRuntimeDevice(t, ctx, runtime, device, sas)
	session, err := device.Connect(ctx)
	must.NoErr(t, err)
	defer session.Close()

	waitRuntimeStatus(t, ctx, runtime, func(status linkeddevices.Status) bool {
		return len(status.Devices) == 1 && status.Devices[0].Connection == "relay"
	})
	selected, ok, err := session.SelectedPair()
	if err != nil || !ok || !selected.Relayed() || selected.LocalCandidateType != "relay" || selected.RemoteCandidateType != "relay" {
		t.Fatalf("device selected pair: ok=%v err=%v stats=%+v", ok, err, selected)
	}

	before := turnConn.in.Load() + turnConn.out.Load()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://peer/v1/sessions", nil)
	response, err := session.HTTPClient().Do(request)
	must.NoErr(t, err)
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || !bytes.Equal(body, payload) {
		t.Fatalf("relayed response bytes = %d, err=%v", len(body), readErr)
	}
	if carried := turnConn.in.Load() + turnConn.out.Load() - before; carried < uint64(len(payload)) {
		t.Fatalf("local TURN carried %d bytes, want at least %d", carried, len(payload))
	}
}
