package acl_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/saremox/redis-operator/cmd/instance/acl"
)

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{name: "empty", content: ""},
		{name: "users and comments", content: "# app users\nuser app on >secret ~app:* +@read\r\n\nUSER ro on #abc ~* +@read\n"},
		{name: "other directive", content: "user app on >x\nrequirepass y\n", wantErr: "line 2: only user directives"},
		{name: "user without name", content: "user\n", wantErr: "line 1: only user directives"},
		{name: "default user", content: "user default on nopass ~* +@all\n", wantErr: "user default itself"},
		{name: "pinger user", content: "user pinger on >x +@all\n", wantErr: "user pinger itself"},
		{name: "quoted name", content: `user "def\x61ult" on nopass`, wantErr: "quotes or backslashes"},
		{name: "duplicate", content: "user a on >1\nuser a on >2\n", wantErr: "line 2: user a is defined twice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := acl.Validate(tt.content)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}
