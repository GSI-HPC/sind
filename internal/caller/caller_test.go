// SPDX-License-Identifier: LGPL-3.0-or-later

package caller

import (
	"errors"
	"os"
	"os/user"
	"testing"

	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/stretchr/testify/assert"
)

func TestCurrent(t *testing.T) {
	t.Cleanup(func() { lookup = user.Current })

	lookup = func() (*user.User, error) { return &user.User{Username: "ada"}, nil }
	assert.Equal(t, &config.Caller{Name: "ada", UID: os.Getuid(), GID: os.Getgid()}, Current())

	lookup = func() (*user.User, error) { return nil, errors.New("no account") }
	assert.Equal(t, &config.Caller{UID: os.Getuid(), GID: os.Getgid()}, Current())
}
