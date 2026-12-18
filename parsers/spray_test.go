package parsers

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func TestSprayResultStringSeparatesStatusAndBodyLength(t *testing.T) {
	cases := []struct {
		status     int
		bodyLength int
		wantFields string
	}{
		{status: 200, bodyLength: 0, wantFields: "200    0  12ms"},
		{status: 200, bodyLength: 12, wantFields: "200   12  12ms"},
		{status: 302, bodyLength: 999, wantFields: "302  999  12ms"},
		{status: 403, bodyLength: 1000, wantFields: "403 1000  12ms"},
		{status: 403, bodyLength: 5768, wantFields: "403 5768  12ms"},
		{status: 200, bodyLength: 123456, wantFields: "200 123456  12ms"},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d_%d", tc.status, tc.bodyLength), func(t *testing.T) {
			res := &SprayResult{
				Source:     CheckSource,
				Status:     tc.status,
				BodyLength: tc.bodyLength,
				Spended:    12,
				UrlString:  "https://example.com/",
			}
			got := res.String()
			if !strings.Contains(got, tc.wantFields) {
				t.Fatalf("SprayResult.String() = %q, want substring %q", got, tc.wantFields)
			}
			fields := strings.Fields(got)
			if len(fields) < 5 || fields[1] != strconv.Itoa(tc.status) || fields[2] != strconv.Itoa(tc.bodyLength) {
				t.Fatalf("SprayResult.String() fields = %q, want status=%d bodyLength=%d as separate tokens", fields, tc.status, tc.bodyLength)
			}
		})
	}
}
