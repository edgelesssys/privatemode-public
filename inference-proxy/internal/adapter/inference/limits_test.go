package inference

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCheckEngineLimits(t *testing.T) {
	ids := func(n int) string {
		s := make([]string, n)
		for i := range s {
			s[i] = strconv.Itoa(i)
		}
		return "[" + strings.Join(s, ",") + "]"
	}
	biases := func(n int) string {
		s := make([]string, n)
		for i := range s {
			s[i] = `"` + strconv.Itoa(i) + `":-1`
		}
		return "{" + strings.Join(s, ",") + "}"
	}
	testCases := map[string]struct {
		body    string
		wantErr bool
	}{
		"no lists":                           {body: `{"model":"m"}`},
		"logit_bias at the limit":            {body: `{"logit_bias":` + biases(1024) + `}`},
		"logit_bias over":                    {body: `{"logit_bias":` + biases(1025) + `}`, wantErr: true},
		"allowed_token_ids at":               {body: `{"allowed_token_ids":` + ids(1024) + `}`},
		"allowed_token_ids over":             {body: `{"allowed_token_ids":` + ids(1025) + `}`, wantErr: true},
		"stop_token_ids at":                  {body: `{"min_tokens":1,"stop_token_ids":` + ids(100) + `}`},
		"stop_token_ids over":                {body: `{"min_tokens":1,"stop_token_ids":` + ids(101) + `}`, wantErr: true},
		"stop_token_ids without min_tokens":  {body: `{"stop_token_ids":` + ids(500) + `}`},
		"stop_token_ids min_tokens 0":        {body: `{"min_tokens":0,"stop_token_ids":` + ids(500) + `}`},
		"stop_token_ids min_tokens string":   {body: `{"min_tokens":" 1_0","stop_token_ids":` + ids(101) + `}`, wantErr: true},
		"stop_token_ids min_tokens true":     {body: `{"min_tokens":true,"stop_token_ids":` + ids(101) + `}`, wantErr: true},
		"stop_token_ids min_tokens fraction": {body: `{"min_tokens":0.5,"stop_token_ids":` + ids(101) + `}`, wantErr: true},
		"stop_token_ids min_tokens null":     {body: `{"min_tokens":null,"stop_token_ids":` + ids(500) + `}`},
		"stop_token_ids min_tokens false":    {body: `{"min_tokens":false,"stop_token_ids":` + ids(500) + `}`},
		"not a list is left to vLLM":         {body: `{"stop_token_ids":"x","logit_bias":null}`},
		"bad_words at the limit":             {body: `{"bad_words":["` + strings.Repeat("a", 511) + `"]}`},
		"bad_words over":                     {body: `{"bad_words":["` + strings.Repeat("a", 512) + `"]}`, wantErr: true},
		"bad_words multi-byte counts bytes":  {body: `{"bad_words":["` + strings.Repeat("é", 256) + `"]}`, wantErr: true},
		"many short bad_words over":          {body: `{"bad_words":[` + strings.TrimSuffix(strings.Repeat(`"abcd",`, 114), ",") + `]}`, wantErr: true},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			err := checkEngineLimits(tc.body)
			if tc.wantErr {
				assert.ErrorIs(t, err, errTooManyEntries)
				return
			}
			assert.NoError(t, err)
		})
	}
}
