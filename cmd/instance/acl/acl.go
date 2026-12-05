// Package acl checks the ACL users file that auth.aclSecretPath gives to
// Redis. The operator checks it before it restarts the pods, and
// redis-instance checks it again at each start, because the kubelet updates
// the mounted Secret also when the operator does not restart a pod.
package acl

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ReservedUsers are the users that the operator configures itself. The
// operator, Sentinel and replication authenticate as default with the
// auth.secretPath password, and the probes use pinger. A file that changes
// them can lock the operator out of Redis.
var ReservedUsers = []string{"default", "pinger"}

// Validate returns an error unless each line of content is empty, a comment
// or a user directive for a user that is not reserved. The file goes into the
// Redis configuration, so another directive, such as requirepass, could
// change more than the users.
func Validate(content string) error {
	seen := map[string]bool{}
	for i, line := range strings.Split(content, "\n") {
		if err := checkLine(line, seen); err != nil {
			return fmt.Errorf("line %d: %w", i+1, err)
		}
	}
	return nil
}

// checkLine checks one line and adds the user that it defines to seen.
func checkLine(line string, seen map[string]bool) error {
	fields := strings.Fields(line)
	if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
		return nil
	}
	name, err := userName(fields)
	if err != nil {
		return err
	}
	// Redis does not start with a duplicate user, so the operator refuses
	// the file before it restarts a pod.
	if seen[name] {
		return fmt.Errorf("user %s is defined twice", name)
	}
	seen[name] = true
	return nil
}

// userName returns the name of the user that the directive in fields
// defines.
func userName(fields []string) (string, error) {
	if !strings.EqualFold(fields[0], "user") || len(fields) < 2 {
		return "", errors.New("only user directives are allowed")
	}
	// Redis unquotes a quoted name, so a quoted name could hide a reserved
	// one.
	name := fields[1]
	if strings.ContainsAny(name, `"'\`) {
		return "", errors.New("user names with quotes or backslashes are not supported")
	}
	if slices.Contains(ReservedUsers, name) {
		return "", fmt.Errorf("the operator configures user %s itself", name)
	}
	return name, nil
}
