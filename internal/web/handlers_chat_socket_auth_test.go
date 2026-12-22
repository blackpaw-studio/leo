package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/devices"
	"github.com/blackpaw-studio/leo/internal/observe"
)

// newSocketDeniedServer is newDeniedServer with a paired-device store, plus
// the open denied-action card for `ls`.
func newSocketDeniedServer(t *testing.T) (chatServer, *devices.Store, string) {
	t.Helper()
	store := devices.NewStore(t.TempDir(), nil)
	cs := newChatServer(t, func(o *Options) { o.Devices = store })
	cs.svc.handles = map[string]resolvedHandle{"assistant": {harnessName: "claude"}}
	cs.s.attention = observe.NewAttentionStore(nil)
	cs.s.attention.RegisterToken("tok-a", "assistant")
	cs.s.endChatLaunchesWithTheirTokens()
	denyAs(t, cs, "tok-a", `{"command":"ls"}`)
	card := waitEvent(t, cs.events, chat.KindPermission)
	return cs, store, card.ID
}

// socketDo sends a request to the unix-socket handler with an optional raw
// Authorization header value.
func socketDo(s *Server, method, path, authorization, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	s.ChatHandler().ServeHTTP(w, req)
	return w
}

func socketAnswer(cs chatServer, cardID, authorization string) *httptest.ResponseRecorder {
	return socketDo(cs.s, http.MethodPost, "/api/v1/chat/assistant/messages/"+cardID+"/answer", authorization, `{"values":["allow"]}`)
}

func pairOverSocket(t *testing.T, cs chatServer, store *devices.Store) string {
	t.Helper()
	code, _, err := store.NewPairingCode()
	if err != nil {
		t.Fatal(err)
	}
	w := socketDo(cs.s, http.MethodPost, "/api/v1/pair", "", `{"pairing_code":"`+code+`","device_name":"Mac"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("socket pair = %d %s", w.Code, w.Body)
	}
	var resp struct {
		Data struct {
			DeviceID string `json:"device_id"`
			Token    string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Data.Token == "" {
		t.Fatalf("pair body = %s (%v)", w.Body, err)
	}
	return resp.Data.Token
}

func TestSocketAnswer_PairedDeviceTokenApprovesDeniedCard(t *testing.T) {
	cs, store, card := newSocketDeniedServer(t)
	token := pairOverSocket(t, cs, store)

	if w := socketAnswer(cs, card, "Bearer "+token); w.Code != http.StatusOK {
		t.Fatalf("socket approve with device token = %d %s", w.Code, w.Body)
	}
	if !isAllow(preapprove(t, cs, preapproveBody("tok-a", "ls"))) {
		t.Fatal("approving over the socket made no grant")
	}
}

func TestSocketAnswer_OperatorTokenApprovesDeniedCard(t *testing.T) {
	cs, _, card := newSocketDeniedServer(t)
	if w := socketAnswer(cs, card, "Bearer "+testAPIToken); w.Code != http.StatusOK {
		t.Fatalf("socket approve with operator token = %d %s", w.Code, w.Body)
	}
	if !isAllow(preapprove(t, cs, preapproveBody("tok-a", "ls"))) {
		t.Fatal("no grant after an operator-token approval")
	}
}

func TestSocketAnswer_BadBearerIs401AndNeverDowngrades(t *testing.T) {
	cs, store, card := newSocketDeniedServer(t)
	token := pairOverSocket(t, cs, store)
	devs, err := store.List()
	if err != nil || len(devs) != 1 {
		t.Fatalf("devices = %v, %v", devs, err)
	}
	if err := store.Revoke(devs[0].ID); err != nil {
		t.Fatal(err)
	}

	for name, header := range map[string]string{
		"revoked device token": "Bearer " + token,
		"unknown token":        "Bearer nope",
		"agent token":          "Bearer " + testAgentToken,
		"empty bearer":         "Bearer ",
		"other scheme":         "Basic " + testAPIToken,
		"bare token":           testAPIToken,
	} {
		if w := socketAnswer(cs, card, header); w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d %s, want 401", name, w.Code, w.Body)
		}
	}
	if isAllow(preapprove(t, cs, preapproveBody("tok-a", "ls"))) {
		t.Fatal("a refused socket answer made a grant")
	}
	// The card is still open: a valid answer afterwards works.
	if w := socketAnswer(cs, card, "Bearer "+testAPIToken); w.Code != http.StatusOK {
		t.Fatalf("answer after refusals = %d %s", w.Code, w.Body)
	}
}

func TestSocketAnswer_NoHeaderStaysForbiddenForDeniedCards(t *testing.T) {
	cs, _, card := newSocketDeniedServer(t)
	if w := socketAnswer(cs, card, ""); w.Code != http.StatusForbidden {
		t.Fatalf("socket approve without a header = %d %s, want 403", w.Code, w.Body)
	}
	if isAllow(preapprove(t, cs, preapproveBody("tok-a", "ls"))) {
		t.Fatal("a headerless socket answer made a grant")
	}
}

func TestSocketAnswer_BearerOnOrdinaryCardStillValidated(t *testing.T) {
	cs, _, _ := newSocketDeniedServer(t)
	// An invalid Bearer is refused before the card is even looked up.
	if w := socketAnswer(cs, "no-such-card", "Bearer nope"); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad bearer on unknown card = %d, want 401", w.Code)
	}
}

func TestSocketPair_BadCodeIsRefused(t *testing.T) {
	cs, _, _ := newSocketDeniedServer(t)
	w := socketDo(cs.s, http.MethodPost, "/api/v1/pair", "", `{"pairing_code":"nope","device_name":"Mac"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("socket pair with a bad code = %d %s, want 401", w.Code, w.Body)
	}
}

func TestSocketPair_CodeIsSingleUse(t *testing.T) {
	cs, store, _ := newSocketDeniedServer(t)
	code, _, err := store.NewPairingCode()
	if err != nil {
		t.Fatal(err)
	}
	body := `{"pairing_code":"` + code + `","device_name":"Mac"}`
	if w := socketDo(cs.s, http.MethodPost, "/api/v1/pair", "", body); w.Code != http.StatusOK {
		t.Fatalf("first pair = %d %s", w.Code, w.Body)
	}
	if w := socketDo(cs.s, http.MethodPost, "/api/v1/pair", "", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("second pair = %d, want 401", w.Code)
	}
}
