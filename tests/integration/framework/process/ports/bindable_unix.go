//go:build linux || darwin

/*
Copyright 2026 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ports

import (
	"errors"
	"syscall"
)

// bindable reports whether a listener on 127.0.0.1:port can be opened now.
//
// The probe holds ForkLock for reading, which forkExec holds for writing, so
// no child is forked with a copy of the probe socket. On Linux forkExec holds
// it until its vfork child has started to exec, so taking it also waits for
// those children. The probe uses raw syscalls because on darwin net.Listen
// takes ForkLock for reading itself, and a second read lock blocks for good
// once a fork is waiting for the first.
func bindable(port int) bool {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		return true
	}
	defer syscall.Close(fd)

	err = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	if err == nil {
		err = syscall.Bind(fd, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}})
	}
	if err == nil {
		err = syscall.Listen(fd, 1)
	}
	return !errors.Is(err, syscall.EADDRINUSE)
}
