package control

import (
	"errors"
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
// and pins the process, and the executable (path, device, inode) is recorded
// at accept. The executable is resolved again for every request, and the peer
// holds caps only while it is still the program it was at accept: a peer that
// has since run execve (or whose identity cannot be read) holds nothing. A
// process that connects as an unlisted program, hands the socket to a child
// and execs into a listed one therefore gains nothing: the identity is the
// accept-time one, and caps only ever go down. The permissions themselves are asked
// again for every request, so a policy reload still applies.
type connPeer struct {
	resolver    peerResolver
	permissions ports.Permissions
	pid         int
	pidfd       *os.File
	pidfdErr    error
	// accepted is the executable at accept; acceptedErr is why it is unknown.
	accepted    peerexe.ExeFile
	acceptedErr error
}

// newConnPeer opens the pidfd of conn's peer and pins its executable. It
// returns nil without permissions: every request then holds domain.CapsAll,
// as in a headless session.
func newConnPeer(conn *net.UnixConn, permissions ports.Permissions, resolver peerResolver, pid int) *connPeer {
	if permissions == nil {
		return nil
	}
	p := &connPeer{resolver: resolver, permissions: permissions, pid: pid}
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
	if p.pidfdErr != nil {
		return p
	}
	var apid int
	p.accepted, apid, p.acceptedErr = resolver.Exe(p.pidfd)
	if apid > 0 {
		p.pid = apid
	}
	return p
}

func (p *connPeer) close() {
	if p != nil && p.pidfd != nil {
		_ = p.pidfd.Close()
	}
}

// errExeChanged: the peer no longer runs the executable pinned at accept.
var errExeChanged = errors.New("peer executable changed since accept")

// caps is what the peer may do right now; see access.
func (p *connPeer) caps() domain.Caps {
	caps, _ := p.access()
	return caps
}

// access is what the peer may do right now, and who it is. The executable is
// resolved again and must equal the one pinned at accept; when it differs, or
// either resolution failed, the peer holds nothing and its Peer carries the
// reason in ExeErr. Otherwise the permissions decide, asked again for every
// request so a policy reload or a revocation applies to open connections.
// Without permissions (nil peer) it holds domain.CapsAll and is anonymous.
func (p *connPeer) access() (domain.Caps, ports.Peer) {
	if p == nil {
		return domain.CapsAll, ports.Peer{}
	}
	switch {
	case p.pidfdErr != nil:
		return 0, ports.Peer{PID: p.pid, ExeErr: p.pidfdErr}
	case p.acceptedErr != nil:
		return 0, ports.Peer{PID: p.pid, ExeErr: p.acceptedErr}
	}
	exe, pid, err := p.resolver.Exe(p.pidfd)
	if pid <= 0 {
		pid = p.pid
	}
	if err != nil {
		return 0, ports.Peer{PID: pid, ExeErr: err}
	}
	if exe != p.accepted {
		return 0, ports.Peer{PID: pid, ExeErr: errExeChanged}
	}
	peer := ports.Peer{PID: pid, Exe: exe.Path, Dev: exe.Dev, Ino: exe.Ino}
	return p.permissions.Caps(peer) & domain.CapsAll, peer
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
