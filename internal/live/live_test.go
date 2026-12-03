package live

import "testing"

func TestTopic(t *testing.T) {
	if got := Topic("abc"); got != "billing:ws:abc" {
		t.Errorf("topic %q", got)
	}
}

// A nil bus is the service without Redis: nothing is published and nothing fails.
func TestPublishWithoutBus(t *testing.T) {
	Publish(t.Context(), nil, "ws", EntityBills)
	PublishAll(t.Context(), nil, EntityBills, []string{"a", "a", "", "b"})
}
