package tallytest_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/tallytest"
)

func TestMemoryStoreContract(t *testing.T) {
	tallytest.RunStoreContract(t, func(*testing.T) tally.Store { return tallytest.NewMemoryStore() })
}

func TestFakeProviderContract(t *testing.T) {
	tallytest.RunProviderContract(t, func(*testing.T) tallytest.ProviderHarness {
		clock := tallytest.NewClock(time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC))
		return tallytest.ProviderHarness{
			Provider: tallytest.NewFakeProvider(clock),
			Now:      clock.Now,
			Sign: func(body []byte, at time.Time) http.Header {
				return tallytest.SignedRequest(tally.ProviderFake, tallytest.FakeWebhookSecret, body, at).Header
			},
			EventBody: tallytest.StripeShapedEvent,
		}
	})
}

func TestPaddleSignature(t *testing.T) {
	at := time.Unix(1700000000, 0)
	r := tallytest.SignedRequest(tally.ProviderPaddle, "pdl_secret", []byte(`{"a":1}`), at)
	got := r.Header.Get("Paddle-Signature")
	const want = "ts=1700000000;h1="
	if len(got) != len(want)+64 || got[:len(want)] != want {
		t.Fatalf("Paddle-Signature = %q", got)
	}
}
