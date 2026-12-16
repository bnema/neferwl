package control

import (
	"net"
	"os"
	"runtime"

	"github.com/bnema/neferwl/internal/adapters/peerexe"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// peerResolver identifies the process behind a connection. The seam keeps the
// kernel out of the grant tests.
type peerResolver interface {
	// Pidfd returns a pidfd of the peer of the connected socket sockFD; the
	// caller closes it.
	Pidfd(sockFD int) (*os.File, error)
	// Exe returns the executable (path and file identity) and the pid behind
	// pidfd now. It fails when the process has exited or its executable was
	// deleted.
	Exe(pidfd *os.File) (exe peerexe.ExeFile, pid int, err error)
}

// linuxPeerResolver resolves through SO_PEERPIDFD (Linux 6.5+) and the proof
// of peerexe.ExeFileOfPidfd. There is no fallback to the SO_PEERCRED pid, so a
// kernel without SO_PEERPIDFD identifies nobody.
type linuxPeerResolver struct{}

func (linuxPeerResolver) Pidfd(sockFD int) (*os.File, error) { return peerexe.Pidfd(sockFD) }

func (linuxPeerResolver) Exe(pidfd *os.File) (peerexe.ExeFile, int, error) {
	defer runtime.KeepAlive(pidfd)
	return peerexe.ExeFileOfPidfd(int(pidfd.Fd()))
}

// connPeer is the identity of one connection's peer. Its pidfd is opened once
// and pins the process; the executable is read again for every request, so a
// peer that has since run execve is judged as the program it became.
type connPeer struct {
	resolver peerResolver
	grants   ports.ControlGrants
	pid      int
	pidfd    *os.File
	pidfdErr error
}

// newConnPeer opens the pidfd of conn's peer. It returns nil without grants:
// every request then holds domain.CapsAll, as in a headless session.
func newConnPeer(conn *net.UnixConn, grants ports.ControlGrants, resolver peerResolver, pid int) *connPeer {
	if grants == nil {
		return nil
	}
	p := &connPeer{resolver: resolver, grants: grants, pid: pid}
	raw, err := conn.SyscallConn()
	if err != nil {
		p.pidfdErr = err
		return p
	}
	var fdErr error
	if err := raw.Control(func(fd uintptr) { p.pidfd, fdErr = resolver.Pidfd(int(fd)) }); err != nil {
		p.pidfd, p.pidfdErr = nil, err
	} else if fdErr != nil {
		p.pidfd, p.pidfdErr = nil, fdErr
	}
	return p
}

func (p *connPeer) close() {
	if p != nil && p.pidfd != nil {
		_ = p.pidfd.Close()
	}
}

// caps is what the peer may do right now: the grants are asked again for every
// request, so a policy reload applies to open connections. A peer that cannot
// be identified is judged by the grants with its error, and holds nothing.
func (p *connPeer) caps() domain.Caps {
	if p == nil {
		return domain.CapsAll
	}
	peer := ports.ControlPeer{PID: p.pid}
	if p.pidfdErr != nil {
		peer.ExeErr = p.pidfdErr
		return p.grants.Caps(peer)
	}
	exe, pid, err := p.resolver.Exe(p.pidfd)
	if pid > 0 {
		peer.PID = pid
	}
	peer.ExeErr = err
	if err == nil {
		peer.Exe, peer.Dev, peer.Ino = exe.Path, exe.Dev, exe.Ino
	}
	return p.grants.Caps(peer)
}

// peerCred returns the credentials SO_PEERCRED reports for conn.
func peerCred(conn *net.UnixConn) (*unix.Ucred, bool) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, false
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) { cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return nil, false
	}
	return cred, credErr == nil && cred != nil
}
