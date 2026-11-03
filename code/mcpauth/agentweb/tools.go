package agentweb

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
)

// tag::tool[]

// NextMeeting is a tool that reads the user's next meeting from the
// calendar API at api, with the user's own credential for the provider
// named calendar.
func NextMeeting(api string) Tool {
	return func(ctx context.Context, s *Service, user string, _ []byte) (string, error) {
		tok, err := s.TokenFor(ctx, user, "calendar")
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/events", nil)
		if err != nil {
			return "", fmt.Errorf("next_meeting: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := s.cfg.Client.Do(req)
		if err != nil {
			return "", fmt.Errorf("next_meeting: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("next_meeting: the calendar answered %s", resp.Status)
		}
		var events []struct {
			Title string `json:"title"`
			Start string `json:"start"`
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err == nil {
			err = json.Unmarshal(b, &events)
		}
		if err != nil {
			return "", fmt.Errorf("next_meeting: %w", err)
		}
		if len(events) == 0 {
			return "Nothing on your calendar.", nil
		}
		return fmt.Sprintf("Next: %q at %s.", events[0].Title, events[0].Start), nil
	}
}

// end::tool[]
