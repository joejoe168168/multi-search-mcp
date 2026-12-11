package apierr

import "testing"

func TestClassify(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   Kind
	}{
		{401, "invalid api key", Invalid},
		{402, "", Quota},
		{403, "Cloudflare: access denied", Rate},
		{403, "Your API key has been revoked", Invalid},
		{403, "monthly quota exceeded", Quota},
		{429, "Too many requests", Rate},
		{429, "You exceeded your current quota, please check your plan and billing", Quota},
		{432, "", Quota},
		{433, "", Quota},
		{400, "bad field", BadRequest},
		{422, "validation", BadRequest},
		{500, "", Transient},
		{503, "", Transient},
	}
	for _, c := range cases {
		if got := Classify(c.status, c.body); got != c.want {
			t.Errorf("Classify(%d, %q) = %s, want %s", c.status, c.body, got, c.want)
		}
	}
}
