package remote

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestDefaultGateways(t *testing.T) {
	table := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
		"wlp0\t00000000\tED561EAC\t0003\t0\t0\t600\t00000000\t0\t0\t0\n" +
		"wlp0\t00561EAC\t00000000\t0001\t0\t0\t600\t00FFFFFF\t0\t0\t0\n" +
		"wan0\t00000000\t01010101\t0003\t0\t0\t700\t00000000\t0\t0\t0\n"
	if got := defaultGateways(table); !slices.Equal(got, []string{"172.30.86.237"}) {
		t.Errorf("the private default gateway only: %v", got)
	}
}

// A phone sharing its connection reports no LAN address: it is the gateway.
func TestLanThroughGateway(t *testing.T) {
	oldAddrs, oldProof := gatewayAddrs, guessProof
	defer func() { gatewayAddrs, guessProof = oldAddrs, oldProof }()
	guessProof = 300 * time.Millisecond
	agent := func(id string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"t":"env","env":{"from":"`+id+`"}}`))
			for {
				if _, _, err := c.ReadMessage(); err != nil {
					return
				}
			}
		}))
	}
	for _, c := range []struct {
		name, id string
		want     string
	}{{"the paired phone", "phone", LAN}, {"another phone", "stranger", OFFLINE}} {
		srv := agent(c.id)
		gatewayAddrs = func(string) []string { return []string{strings.TrimPrefix(srv.URL, "http://")} }
		l := NewLink(nil, "phone", "", nil, func(map[string]any, string) {}, func(string) {}, nil)
		l.Start()
		time.Sleep(900 * time.Millisecond)
		if got := l.State(); got != c.want {
			t.Errorf("%s as the gateway: %s, want %s", c.name, got, c.want)
		}
		l.Stop()
		time.Sleep(100 * time.Millisecond)
		srv.CloseClientConnections()
		srv.Close()
	}
}
