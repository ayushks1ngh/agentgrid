// Package secretenv lets a secret come from a file instead of the environment (ADR-078).
// For each name given, if NAME_FILE is set, the file's contents (without a trailing newline)
// become NAME. Vault Agent, the External Secrets operator, the Secrets Store CSI driver and
// plain Kubernetes secret volumes all deliver secrets as files, so a daemon never needs a
// secret in its environment, where `ps`, crash dumps and child processes can see it.
package secretenv

import (
	"fmt"
	"os"
	"strings"
)

// maxSecret is far more than any key, token or connection string needs.
const maxSecret = 64 << 10

// Load reads NAME_FILE into NAME for each name. Setting both NAME and NAME_FILE is an
// error, as is a file that cannot be read, is empty or is too large: a daemon must not
// start with a secret it did not mean to have.
func Load(names ...string) error {
	for _, n := range names {
		path := os.Getenv(n + "_FILE")
		if path == "" {
			continue
		}
		if os.Getenv(n) != "" {
			return fmt.Errorf("secretenv: both %s and %s_FILE are set; use one", n, n)
		}
		st, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("secretenv: %s_FILE: %w", n, err)
		}
		if st.IsDir() || st.Size() > maxSecret {
			return fmt.Errorf("secretenv: %s_FILE must be a file of at most %d bytes", n, maxSecret)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("secretenv: %s_FILE: %w", n, err)
		}
		v := strings.TrimRight(string(b), "\r\n")
		if v == "" {
			return fmt.Errorf("secretenv: %s_FILE is empty", n)
		}
		if err := os.Setenv(n, v); err != nil {
			return err
		}
		os.Unsetenv(n + "_FILE")
	}
	return nil
}
