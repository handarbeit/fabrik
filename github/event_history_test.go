package github

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The 422 body below is built from the message quoted in #2677. A real captured
// body was not available (ADR 2677); the status plus the message phrase is the
// discriminator.
const tooLargeBody = `{"message":"This issue has more than 10,000 events. Its complete event history cannot be returned by this endpoint.","documentation_url":"https://docs.github.com/rest/issues/events","status":"422"}`

func labelTimeErr(t *testing.T, status int, body string) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	c := NewClientWithBaseURL("token", srv.URL)
	_, err := c.FetchLabelAppliedAt("o", "r", 1, "stage:Done:complete")
	return err
}

func TestFetchLabelAppliedAt_EventHistoryTooLarge(t *testing.T) {
	err := labelTimeErr(t, 422, tooLargeBody)
	if !errors.Is(err, ErrEventHistoryTooLarge) {
		t.Fatalf("want ErrEventHistoryTooLarge, got %v", err)
	}
	if !errors.Is(err, ErrUnprocessableEntity) {
		t.Errorf("must still match ErrUnprocessableEntity, got %v", err)
	}
	if IsTransportError(err) {
		t.Errorf("must not be a transport error")
	}
}

func TestFetchLabelAppliedAt_Other422sAreNotEventHistoryTooLarge(t *testing.T) {
	for name, body := range map[string]string{
		"different message": `{"message":"Validation Failed"}`,
		"label exists":      `{"message":"Validation Failed","errors":[{"resource":"Label","code":"already_exists","field":"name"}]}`,
		"empty":             ``,
		"not json":          `This issue has more than 10,000 events.`,
		"errors only":       `{"errors":[{"message":"more than 10,000 events"}]}`,
	} {
		err := labelTimeErr(t, 422, body)
		if errors.Is(err, ErrEventHistoryTooLarge) {
			t.Errorf("%s: matched ErrEventHistoryTooLarge", name)
		}
		if !errors.Is(err, ErrUnprocessableEntity) {
			t.Errorf("%s: want ErrUnprocessableEntity, got %v", name, err)
		}
	}
}

func TestFetchLabelAppliedAt_OtherStatusesAreNotEventHistoryTooLarge(t *testing.T) {
	for _, status := range []int{403, 404, 500} {
		if err := labelTimeErr(t, status, tooLargeBody); errors.Is(err, ErrEventHistoryTooLarge) {
			t.Errorf("status %d matched ErrEventHistoryTooLarge", status)
		}
	}
}

func TestFetchIssue_ClosedAt(t *testing.T) {
	cases := map[string]struct {
		body string
		want time.Time
	}{
		"closed": {`{"number":1,"state":"closed","closed_at":"2026-12-04T10:00:00Z"}`, time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)},
		"open":   {`{"number":1,"state":"open","closed_at":null}`, time.Time{}},
		"absent": {`{"number":1,"state":"open"}`, time.Time{}},
	}
	for name, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(tc.body))
		}))
		c := NewClientWithBaseURL("token", srv.URL)
		issue, err := c.FetchIssue("o", "r", 1)
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !issue.ClosedAt.Equal(tc.want) {
			t.Errorf("%s: ClosedAt = %v, want %v", name, issue.ClosedAt, tc.want)
		}
	}
}
