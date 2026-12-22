package upstream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/whtsky/copilot2api/internal/copilot"
)

type stubTokenProvider struct {
	baseURL string
	profile copilot.Profile
}

func (s stubTokenProvider) GetToken(context.Context) (string, error) {
	return "upstream-token", nil
}

func (s stubTokenProvider) GetBaseURL() string { return s.baseURL }

func (s stubTokenProvider) HeaderProfile() copilot.Profile { return s.profile }

func TestDoSessionHeaders(t *testing.T) {
	sessionNames := []string{"X-Interaction-Id", "X-Session-Affinity", "X-Session-Id"}
	cases := []struct {
		name   string
		values []string
	}{
		{"absent", nil},
		{"single", []string{"Original-Value_123"}},
		{"repeated", []string{"first-value", "Second-Value,third"}},
		{"empty", []string{""}},
	}
	for _, profile := range []copilot.Profile{copilot.ProfileEditor, copilot.ProfileOpencode} {
		for _, stream := range []bool{false, true} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", profile, stream, tc.name), func(t *testing.T) {
					received := make(chan http.Header, 1)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						received <- r.Header.Clone()
						fmt.Fprint(w, `{}`)
					}))
					defer server.Close()

					incoming := http.Header{}
					for _, name := range sessionNames {
						for _, value := range tc.values {
							incoming.Add(name, value)
						}
					}
					for _, name := range []string{
						"Authorization", "X-Api-Key", "User-Agent", "Editor-Version",
						"Editor-Plugin-Version", "Copilot-Integration-Id", "Openai-Intent",
						"X-Initiator", "X-Request-Id", "X-Github-Api-Version",
						"Content-Type", "Accept", "Cache-Control", "Anthropic-Beta", "X-Unrelated",
					} {
						incoming.Set(name, "client-value")
					}
					before := incoming.Clone()
					extra := map[string]string{
						"Content-Type":      "application/custom+json",
						"Accept":            "application/custom",
						"Cache-Control":     "no-cache",
						"anthropic-version": "2023-06-01",
						"anthropic-beta":    "filtered-beta",
					}
					client := NewClient(stubTokenProvider{server.URL, profile}, nil)
					resp, _, err := client.Do(context.Background(), Request{
						Endpoint:       "/test",
						Stream:         stream,
						ExtraHeaders:   extra,
						SessionHeaders: incoming,
					})
					if err != nil {
						t.Fatal(err)
					}
					if resp != nil {
						resp.Body.Close()
					}
					got := <-received
					for _, name := range sessionNames {
						if !reflect.DeepEqual(got.Values(name), tc.values) {
							t.Errorf("%s = %q, want %q", name, got.Values(name), tc.values)
						}
					}
					want := httptest.NewRequest(http.MethodPost, "/", nil)
					copilot.AddHeadersForProfile(want, "upstream-token", profile)
					for name, value := range extra {
						want.Header.Set(name, value)
					}
					for name, values := range want.Header {
						if name == "X-Request-Id" {
							if got.Get(name) == "" || got.Get(name) == "client-value" {
								t.Errorf("editor request ID was not generated: %q", got.Get(name))
							}
							continue
						}
						if !reflect.DeepEqual(got.Values(name), values) {
							t.Errorf("%s = %q, want %q", name, got.Values(name), values)
						}
					}
					for _, name := range []string{"X-Api-Key", "X-Unrelated"} {
						if got.Get(name) != "" {
							t.Errorf("%s must not be forwarded", name)
						}
					}
					if profile == copilot.ProfileOpencode {
						for _, name := range []string{"X-Request-Id", "Editor-Version", "Editor-Plugin-Version", "Copilot-Integration-Id"} {
							if got.Get(name) != "" {
								t.Errorf("%s must remain absent in opencode profile", name)
							}
						}
					}
					if !reflect.DeepEqual(incoming, before) {
						t.Error("incoming headers were mutated")
					}
				})
			}
		}
	}
}

func TestMaxRequestBodyBytes(t *testing.T) {
	if MaxRequestBody != 32<<20 {
		t.Fatalf("MaxRequestBody = %d, want %d", MaxRequestBody, 32<<20)
	}

	cases := []struct {
		name string
		env  string
		want int64
	}{
		{"unset", "", 32 << 20},
		{"whitespace", "   ", 32 << 20},
		{"valid_1mb", "1", 1 << 20},
		{"valid_64mb", "64", 64 << 20},
		{"zero_invalid", "0", 32 << 20},
		{"negative_invalid", "-10", 32 << 20},
		{"non_numeric", "abc", 32 << 20},
		{"overflow", "9223372036854775807", 32 << 20},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(MaxRequestBodyEnvVar, tc.env)
			if got := MaxRequestBodyBytes(); got != tc.want {
				t.Fatalf("MaxRequestBodyBytes() with %q = %d, want %d", tc.env, got, tc.want)
			}
		})
	}
}
