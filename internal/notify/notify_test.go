package notify

import "testing"

func TestMoney(t *testing.T) {
	for _, tt := range []struct {
		minor int64
		code  string
		want  string
	}{
		{1_250_000, "VND", "1,250,000 VND"}, {1250, "USD", "12.50 USD"}, {-5, "USD", "-0.05 USD"}, {0, "VND", "0 VND"},
	} {
		if got := Money(tt.minor, tt.code); got != tt.want {
			t.Errorf("Money(%d, %s) = %q, want %q", tt.minor, tt.code, got, tt.want)
		}
	}
}
