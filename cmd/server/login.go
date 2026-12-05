package main

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
)

// Packet layouts follow rathena src/common/packets.hpp for PACKETVER 20211103.
const (
	headerAcceptLogin = 0xac4 // AC_ACCEPT_LOGIN (PACKETVER >= 20170315)
	headerRefuseLogin = 0x83e // AC_REFUSE_LOGIN (PACKETVER >= 20120000)
	headerNotifyBan   = 0x81  // SC_NOTIFY_BAN
	headerAckHash     = 0x1dc // AC_ACK_HASH
	headerOTPResult   = 0xae3 // TC_RESULT
)

// Fixed sizes of client packets; -1 means the length is in bytes 2..3.
var loginPacketLen = map[uint16]int{
	0x0064: 55, // CA_LOGIN
	0x0277: 84, // CA_LOGIN_PCBANG
	0x02b0: 85, // CA_LOGIN_CHANNEL
	0x01dd: 47, // CA_LOGIN2 (md5)
	0x01fa: 48, // CA_LOGIN3 (md5)
	0x027c: 60, // CA_LOGIN4 (md5)
	0x0825: -1, // CA_SSO_LOGIN_REQ
	0x0200: 26, // CA_CONNECT_INFO_CHANGED (keepalive)
	0x0204: 18, // CA_EXE_HASHCHECK
	0x01db: 2,  // CA_REQ_HASH
	0x0acf: 68, // CT_AUTH (OTP)
}

// Refuse codes, see logclif_auth_failed in rathena.
const (
	refuseUnregistered  = 0
	refuseWrongPassword = 1
	refuseRejected      = 3
)

// rathena defaults for acc_name_min_length / password_min_length.
const minNameLength, minPasswordLength = 4, 4

type Account struct {
	ID       uint32
	UserID   string
	Password string
	Sex      byte // 'M' or 'F'
}

type ServerEntry struct {
	IP    net.IP
	Port  uint16
	Name  string
	Users uint16
	Type  uint16
	New   uint16
}

// AuthNode is what the char-server will later verify the client against.
type AuthNode struct {
	AccountID, LoginID1, LoginID2 uint32
	Sex                           byte
	IP                            net.IP
}

type LoginServer struct {
	CharServers []ServerEntry
	Store       Store // nil = accounts live only in memory

	mu       sync.Mutex
	accounts map[string]*Account
	auth     map[uint32]AuthNode
}

func NewLoginServer() *LoginServer {
	return &LoginServer{accounts: map[string]*Account{}, auth: map[uint32]AuthNode{}}
}

// AddAccount registers an in-memory account. IDs start at 2000000 like rathena.
func (s *LoginServer) AddAccount(user, pass string, sex byte) *Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addAccountLocked(user, pass, sex)
}

func (s *LoginServer) addAccountLocked(user, pass string, sex byte) *Account {
	a := &Account{ID: 2000000 + uint32(len(s.accounts)), UserID: user, Password: pass, Sex: sex}
	s.accounts[user] = a
	return a
}

// TakeAuthNode returns and removes the pending auth for an account, like rathena's 0x2712 check.
func (s *LoginServer) TakeAuthNode(accountID uint32) (AuthNode, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.auth[accountID]
	delete(s.auth, accountID)
	return n, ok
}

// PutAuthNode makes n pending again, so the client can re-enter the char-server with the same login IDs
// (char select from the map-server).
func (s *LoginServer) PutAuthNode(n AuthNode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auth[n.AccountID] = n
}

func (s *LoginServer) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

type session struct {
	conn   net.Conn
	md5key []byte
}

func (s *LoginServer) handle(c net.Conn) {
	defer c.Close()
	log.Printf("connection from %s", c.RemoteAddr())
	sess := &session{conn: c}
	for {
		pkt, err := readPacket(c, loginPacketLen)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("%s: %v", c.RemoteAddr(), err)
			}
			return
		}
		if err := s.dispatch(sess, pkt); err != nil {
			log.Printf("%s: %v", c.RemoteAddr(), err)
			return
		}
	}
}

func readPacket(r io.Reader, packetLen map[uint16]int) ([]byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, err
	}
	cmd := binary.LittleEndian.Uint16(head)
	n, ok := packetLen[cmd]
	if !ok {
		return nil, fmt.Errorf("unknown packet 0x%04x", cmd)
	}
	if n == -1 {
		lb := make([]byte, 2)
		if _, err := io.ReadFull(r, lb); err != nil {
			return nil, err
		}
		head = append(head, lb...)
		n = int(binary.LittleEndian.Uint16(lb))
		if n < 4 || n > 4096 {
			return nil, fmt.Errorf("bad length %d for packet 0x%04x", n, cmd)
		}
	}
	pkt := make([]byte, n)
	copy(pkt, head)
	if _, err := io.ReadFull(r, pkt[len(head):]); err != nil {
		return nil, err
	}
	return pkt, nil
}

func cstr(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

func (s *LoginServer) dispatch(sess *session, p []byte) error {
	cmd := binary.LittleEndian.Uint16(p)
	switch cmd {
	case 0x0064, 0x0277, 0x02b0: // raw password at 30..54
		pass := cstr(p[30:54])
		return s.login(sess, cstr(p[6:30]), pass, func(a *Account) bool { return a.Password == pass })
	case 0x0825: // SSO: rathena uses the token as password
		if len(p) < 92 {
			return fmt.Errorf("short SSO packet")
		}
		token := cstr(p[92:])
		return s.login(sess, cstr(p[9:33]), token, func(a *Account) bool { return a.Password == token })
	case 0x01dd, 0x01fa, 0x027c: // md5(key+pass) or md5(pass+key) at 30..46
		if sess.md5key == nil {
			return s.refuse(sess, refuseRejected)
		}
		hash := p[30:46]
		return s.login(sess, cstr(p[6:30]), "", func(a *Account) bool {
			h1 := md5.Sum(append(append([]byte{}, sess.md5key...), a.Password...))
			h2 := md5.Sum(append([]byte(a.Password), sess.md5key...))
			return bytes.Equal(hash, h1[:]) || bytes.Equal(hash, h2[:])
		})
	case 0x01db:
		sess.md5key = make([]byte, 12)
		for i := range sess.md5key {
			sess.md5key[i] = byte(1 + randUint32()%255) // no NUL bytes, like MD5_Salt
		}
		out := binary.LittleEndian.AppendUint16(nil, headerAckHash)
		out = binary.LittleEndian.AppendUint16(out, uint16(4+len(sess.md5key)))
		return write(sess, append(out, sess.md5key...))
	case 0x0acf:
		out := make([]byte, 34)
		binary.LittleEndian.PutUint16(out, headerOTPResult)
		binary.LittleEndian.PutUint16(out[2:], 34)
		copy(out[8:28], "S1000")
		copy(out[28:34], "token")
		return write(sess, out)
	case 0x0200, 0x0204: // keepalive / exe hash: ignored
		return nil
	}
	return nil
}

// login authenticates user. rawPass is the plain password, or "" when the client sent a hash.
func (s *LoginServer) login(sess *session, user, rawPass string, checkPass func(*Account) bool) error {
	log.Printf("login request for %q from %s", user, sess.conn.RemoteAddr())
	if n := len(user); n > 2 && user[n-2] == '_' && strings.IndexByte("MmFf", user[n-1]) >= 0 {
		if rawPass == "" { // like rathena: no creation from hashed passwords
			return s.refuse(sess, refuseUnregistered)
		}
		sex := user[n-1] &^ 0x20 // uppercase m/f
		user = user[:n-2]
		if code, ok := s.register(user, rawPass, sex); !ok {
			return s.refuse(sess, code)
		}
	}
	acc, err := s.account(user)
	if err != nil {
		log.Printf("login: loading account %q: %v", user, err)
		return s.refuse(sess, refuseRejected)
	}
	switch {
	case acc == nil || acc.Sex == 'S': // 'S' is rathena's char/map-server account, never a player
		return s.refuse(sess, refuseUnregistered)
	case !checkPass(acc):
		return s.refuse(sess, refuseWrongPassword)
	case len(s.CharServers) == 0:
		return write(sess, []byte{byte(headerNotifyBan), headerNotifyBan >> 8, 1}) // 1 = server closed
	}

	node := AuthNode{AccountID: acc.ID, LoginID1: randUint32(), LoginID2: randUint32(), Sex: acc.Sex}
	if tcp, ok := sess.conn.RemoteAddr().(*net.TCPAddr); ok {
		node.IP = tcp.IP
	}
	s.mu.Lock()
	s.auth[acc.ID] = node
	s.mu.Unlock()
	if s.Store != nil {
		if err := s.Store.RecordLogin(acc.ID, node.IP.String()); err != nil {
			log.Printf("login: recording login of %q: %v", user, err)
		}
	}

	log.Printf("account %q (%d) accepted", user, acc.ID)
	return write(sess, buildAcceptLogin(node, s.CharServers))
}

// account finds user in memory, then in the Store, caching what the Store returns. nil means no such account.
func (s *LoginServer) account(user string) (*Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.accounts[user]; ok || s.Store == nil {
		return a, nil
	}
	a, err := s.Store.LoadAccount(user)
	if a != nil {
		s.accounts[user] = a
	}
	return a, err
}

// register creates an account from a "user_M"/"user_F" login, following rathena's login_mmo_auth_new.
// shortcut: no registration flood limit (rathena allowed_regs/time_allowed), add one before exposing publicly.
func (s *LoginServer) register(user, pass string, sex byte) (uint32, bool) {
	if len(user) < minNameLength || len(pass) < minPasswordLength {
		return refuseWrongPassword, false
	}
	// the lock covers the existence check and the insert: rathena's login.userid is not a unique key
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := s.accounts[user]
	if existing == nil && s.Store != nil {
		var err error
		if existing, err = s.Store.LoadAccount(user); err != nil {
			log.Printf("login: loading account %q: %v", user, err)
			return refuseRejected, false
		}
	}
	if existing != nil {
		log.Printf("account %q already exists", user)
		return refuseWrongPassword, false
	}
	var a *Account
	if s.Store != nil {
		var err error
		if a, err = s.Store.CreateAccount(user, pass, sex); err != nil {
			log.Printf("login: creating account %q: %v", user, err)
			return refuseRejected, false
		}
		s.accounts[user] = a
	} else {
		a = s.addAccountLocked(user, pass, sex)
	}
	log.Printf("account created: %q (id %d, sex %c)", user, a.ID, sex)
	return 0, true
}

func buildAcceptLogin(n AuthNode, servers []ServerEntry) []byte {
	const head, sub = 64, 160
	out := make([]byte, head+sub*len(servers))
	le := binary.LittleEndian
	le.PutUint16(out[0:], headerAcceptLogin)
	le.PutUint16(out[2:], uint16(len(out)))
	le.PutUint32(out[4:], n.LoginID1)
	le.PutUint32(out[8:], n.AccountID)
	le.PutUint32(out[12:], n.LoginID2)
	// 16..19 last_ip, 20..45 last_login: unused
	if n.Sex == 'M' {
		out[46] = 1
	}
	// 47..63 web auth token: empty
	for i, cs := range servers {
		o := out[head+i*sub:]
		copy(o[0:4], cs.IP.To4()) // network byte order
		le.PutUint16(o[4:], cs.Port)
		copy(o[6:25], cs.Name) // 20 bytes, keep NUL terminator
		le.PutUint16(o[26:], cs.Users)
		le.PutUint16(o[28:], cs.Type)
		le.PutUint16(o[30:], cs.New)
	}
	return out
}

func (s *LoginServer) refuse(sess *session, code uint32) error {
	log.Printf("%s: login refused (code %d)", sess.conn.RemoteAddr(), code)
	out := make([]byte, 26)
	binary.LittleEndian.PutUint16(out, headerRefuseLogin)
	binary.LittleEndian.PutUint32(out[2:], code)
	return write(sess, out)
}

func write(sess *session, b []byte) error {
	_, err := sess.conn.Write(b)
	return err
}

func randUint32() uint32 {
	var b [4]byte
	rand.Read(b[:])
	return binary.LittleEndian.Uint32(b[:])
}
