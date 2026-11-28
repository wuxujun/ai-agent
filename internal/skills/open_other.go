//go:build !unix

package skills

import (
	"fmt"
	"os"
)

func openSkillFile(_ *os.Root, _ string) (*os.File, error) {
	return nil, fmt.Errorf("skills: safe resource reads are unsupported on this platform")
}
