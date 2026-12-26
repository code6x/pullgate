package winsecure

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Account is a virtual account for one run of check or summary (DESIGN.md,
// "Windows", "check and summary"). Windows makes it for this logon only:
// it has a new random SID, no password, no profile and no entry in the list
// of users, and nothing on the PC names it. Its token has no privilege, no
// administrator group and low integrity.
type Account struct {
	Token windows.Token
	SID   *windows.SID
	name  string
}

// The domain of virtual accounts, S-1-5-111, with the name that OpenSSH for
// Windows also gives it for its own virtual accounts.
const (
	virtualDomain    = "VIRTUAL USERS"
	virtualDomainSID = "S-1-5-111"
)

const (
	logonInteractive     = 2 // LOGON32_LOGON_INTERACTIVE
	logonProviderVirtual = 4 // LOGON32_PROVIDER_VIRTUAL
	disableMaxPrivilege  = 1 // DISABLE_MAX_PRIVILEGE: every privilege but SeChangeNotify
	mapAdd               = 0 // LsaSidNameMappingOperation_Add
	mapRemove            = 1 // LsaSidNameMappingOperation_Remove
	mapNameCollision     = 2 // LsaSidNameMappingOperation_NameCollision
	mapSIDCollision      = 3 // LsaSidNameMappingOperation_SidCollision
)

var (
	advapi32                 = windows.NewLazySystemDLL("advapi32.dll")
	procSidNameMapping       = advapi32.NewProc("LsaManageSidNameMapping")
	procLsaFreeMemory        = advapi32.NewProc("LsaFreeMemory")
	procLogonUserExExW       = advapi32.NewProc("LogonUserExExW")
	procCreateRestricted     = advapi32.NewProc("CreateRestrictedToken")
	procLookupPrivilegeNameW = advapi32.NewProc("LookupPrivilegeNameW")

	wtsapi32               = windows.NewLazySystemDLL("wtsapi32.dll")
	procEnumerateProcesses = wtsapi32.NewProc("WTSEnumerateProcessesW")
	procFreeMemory         = wtsapi32.NewProc("WTSFreeMemory")
)

// lsaMapping is LSA_SID_NAME_MAPPING_OPERATION_INPUT: the form for an add;
// the form for a remove is its first two fields.
type lsaMapping struct {
	Domain, Account windows.NTUnicodeString
	SID             *windows.SID
	Flags           uint32
}

// mapping adds or removes the name of a virtual account. It returns the
// error code of LSA when there is one.
func mapping(op uintptr, account string, sid *windows.SID) (uint32, error) {
	domain, err := windows.NewNTUnicodeString(virtualDomain)
	if err != nil {
		return 0, err
	}
	in := lsaMapping{Domain: *domain, SID: sid}
	if account != "" {
		name, err := windows.NewNTUnicodeString(account)
		if err != nil {
			return 0, err
		}
		in.Account = *name
	}
	var out *uint32
	status, _, _ := procSidNameMapping.Call(op, uintptr(unsafe.Pointer(&in)), uintptr(unsafe.Pointer(&out))) //nolint:gosec // documented Win32 structures
	code := uint32(0)
	if out != nil {
		code = *out
		_, _, _ = procLsaFreeMemory.Call(uintptr(unsafe.Pointer(out))) //nolint:gosec // LSA allocated it
	}
	if status != 0 {
		return code, windows.NTStatus(status) //nolint:gosec // an NTSTATUS has 32 bits
	}
	return 0, nil
}

// NewAccount makes a virtual account and its restricted token. Only SYSTEM
// can do it. It checks the token that Windows gave, and fails when it has
// more rights than it must have.
func NewAccount() (*Account, error) {
	a, err := newAccount()
	if err != nil {
		return nil, fmt.Errorf("make the one-time account of check and summary: %w", err)
	}
	return a, nil
}

func newAccount() (*Account, error) {
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	if !me.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return nil, errors.New("this process is not SYSTEM. Fix: let the pullgate task run as SYSTEM, as install.ps1 makes it")
	}
	if err := NotInDomain(); err != nil {
		return nil, err
	}
	domain, err := windows.StringToSid(virtualDomainSID)
	if err != nil {
		return nil, err
	}
	a := &Account{}
	err = withPrivileges(func() error { return a.make(domain) }, "SeTcbPrivilege")
	if err == nil {
		err = a.check()
	}
	if err != nil {
		_ = a.Close()
		return nil, fmt.Errorf("%w. Fix: check that the policies of this PC let Users log on, or remove check and summary from [commands]", err)
	}
	return a, nil
}

// make names the account and logs it on. The caller closes it.
func (a *Account) make(domain *windows.SID) error {
	// The domain can be there already, from an earlier run or OpenSSH.
	if code, err := mapping(mapAdd, "", domain); err != nil && code != mapNameCollision && code != mapSIDCollision {
		return fmt.Errorf("name the domain of virtual accounts (code %d): %w", code, err)
	}
	var r [20]byte
	if _, err := rand.Read(r[:]); err != nil {
		return err
	}
	text := virtualDomainSID
	for i := 0; i < len(r); i += 4 {
		text += fmt.Sprintf("-%d", binary.LittleEndian.Uint32(r[i:]))
	}
	sid, err := windows.StringToSid(text)
	if err != nil {
		return err
	}
	a.name = "pullgate_" + hex.EncodeToString(r[:5])
	if code, err := mapping(mapAdd, a.name, sid); err != nil {
		return fmt.Errorf("name the account (code %d): %w", code, err)
	}
	a.SID = sid
	return a.logon()
}

// NotInDomain refuses a PC that is in a domain: there, Windows may let a
// virtual account use the network as the computer account of the PC, and
// that is more than a check may have.
func NotInDomain() error {
	var name *uint16
	var kind uint32
	if err := windows.NetGetJoinInformation(nil, &name, &kind); err != nil {
		return fmt.Errorf("ask if this PC is in a domain: %w", err)
	}
	_ = windows.NetApiBufferFree((*byte)(unsafe.Pointer(name))) //nolint:gosec // Windows allocated it
	if kind != windows.NetSetupWorkgroupName && kind != windows.NetSetupUnjoined {
		return errors.New("this PC is in a domain, and check and summary do not work there: they could use the network as the PC. Fix: remove them from [commands]")
	}
	return nil
}

func (a *Account) logon() error {
	user, err := windows.UTF16PtrFromString(a.name)
	if err != nil {
		return err
	}
	domain, err := windows.UTF16PtrFromString(virtualDomain)
	if err != nil {
		return err
	}
	var empty uint16
	var full windows.Token
	ok, _, err := procLogonUserExExW.Call(uintptr(unsafe.Pointer(user)), uintptr(unsafe.Pointer(domain)), uintptr(unsafe.Pointer(&empty)), //nolint:gosec // documented Win32 call
		logonInteractive, logonProviderVirtual, 0, uintptr(unsafe.Pointer(&full)), 0, 0, 0, 0) //nolint:gosec // documented Win32 call
	if ok == 0 {
		return fmt.Errorf("log on the account: %w", err)
	}
	defer func() { _ = full.Close() }()
	// The commands need none of the groups that a logon at the PC gives, such
	// as INTERACTIVE, nor the groups of this PC that hold one of them: on
	// some PCs INTERACTIVE is in Performance Log Users. check looks if one is
	// left. The SIDs in drop point into groups.
	groups, err := full.GetTokenGroups()
	if err != nil {
		return err
	}
	var drop []windows.SIDAndAttributes
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_INTEGRITY == 0 && !plainGroup(g) {
			drop = append(drop, windows.SIDAndAttributes{Sid: g.Sid})
		}
	}
	ok, _, err = procCreateRestricted.Call(uintptr(full), disableMaxPrivilege, uintptr(len(drop)), uintptr(unsafe.Pointer(unsafe.SliceData(drop))), 0, 0, 0, 0, uintptr(unsafe.Pointer(&a.Token))) //nolint:gosec // documented Win32 call
	runtime.KeepAlive(groups)
	if ok == 0 {
		return fmt.Errorf("restrict the token: %w", err)
	}
	low, err := windows.CreateWellKnownSid(windows.WinLowLabelSid)
	if err != nil {
		return err
	}
	label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: low, Attributes: windows.SE_GROUP_INTEGRITY}}
	if err := windows.SetTokenInformation(a.Token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), label.Size()); err != nil { //nolint:gosec // documented Win32 structure
		return fmt.Errorf("lower the integrity of the token: %w", err)
	}
	return nil
}

// plainGroup says if a command may have the group g: the groups of every
// user, the logon SID (S-1-5-5-X-Y), the authentication type (S-1-5-64-N),
// the domain of virtual accounts, and a group that only denies.
func plainGroup(g windows.SIDAndAttributes) bool {
	if g.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY != 0 || g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
		return true
	}
	switch s := g.Sid.String(); s {
	case "S-1-1-0", "S-1-2-0", "S-1-5-11", "S-1-5-15", "S-1-5-32-545": // Everyone, LOCAL, Authenticated Users, This Organization, Users
		return true
	case virtualDomainSID, virtualDomainSID + "-0":
		return true
	default:
		return strings.HasPrefix(s, "S-1-5-64-")
	}
}

// checkGroups refuses the groups of a token when one of them is not plain,
// or when the integrity is not low.
func checkGroups(groups []windows.SIDAndAttributes) error {
	low := false
	for _, g := range groups {
		if g.Attributes&windows.SE_GROUP_INTEGRITY != 0 {
			if s := g.Sid.String(); s != "S-1-16-4096" {
				return fmt.Errorf("the token has the integrity %s, not low", s)
			}
			low = true
			continue
		}
		if !plainGroup(g) {
			return fmt.Errorf("the token is in the group %s, which it must not have", g.Sid)
		}
	}
	if !low {
		return errors.New("the token has no integrity level")
	}
	return nil
}

// check refuses a token that has more rights than a command needs: another
// user, a privilege but SeChangeNotify, a group of the PC but Users, or an
// integrity over low.
func (a *Account) check() error {
	user, err := a.Token.GetTokenUser()
	if err != nil {
		return err
	}
	if !user.User.Sid.Equals(a.SID) {
		return errors.New("the logon gave the token of another user")
	}
	if a.Token.IsElevated() {
		return errors.New("the token is elevated")
	}
	groups, err := a.Token.GetTokenGroups()
	if err != nil {
		return err
	}
	if err := checkGroups(groups.AllGroups()); err != nil {
		return err
	}
	names, err := privileges(a.Token)
	if err != nil {
		return err
	}
	for _, n := range names {
		if n != "SeChangeNotifyPrivilege" {
			return fmt.Errorf("the token has the privilege %s", n)
		}
	}
	return nil
}

// EndProcesses ends every process of the account, also one that left its
// job. It returns an error when one still runs, or when that is not known.
func (a *Account) EndProcesses() error {
	var err error
	n, none := 0, 0
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if n, err = killUser(a.SID); err != nil || n > 0 {
			none = 0
			continue
		}
		// Three empty lists: a service of Windows can still be about to
		// start a process that the account asked for.
		if none++; none == 3 {
			return nil
		}
	}
	return errors.Join(fmt.Errorf("%d processes of the check still run. Fix: restart the PC, then read what the script starts", n), err)
}

// Close ends every process of the account and removes the account. No
// later run has the same SID. An error means that something of it stays.
func (a *Account) Close() error {
	if a.SID == nil {
		return nil
	}
	err := a.EndProcesses()
	rerr := withPrivileges(func() error {
		_, err := mapping(mapRemove, a.name, nil)
		return err
	}, "SeTcbPrivilege")
	if rerr != nil {
		err = errors.Join(err, fmt.Errorf("remove the one-time account of the check: %w. Fix: restart the PC", rerr))
	}
	_ = a.Token.Close()
	a.Token, a.SID = 0, nil
	return err
}

// wtsProcess is WTS_PROCESS_INFOW.
type wtsProcess struct {
	session, pid uint32
	name         *uint16
	sid          *windows.SID
}

// killUser ends the processes of sid, and returns how many it found. The
// list of Windows names the user of each process, so a process cannot hide
// with an ACL of its own.
func killUser(sid *windows.SID) (int, error) {
	pids, err := processesOf(sid)
	if err != nil || len(pids) == 0 {
		return 0, err
	}
	// While a handle is open, Windows gives the process ID to no other
	// process. So the second list says for sure whose process it is.
	open := map[uint32]windows.Handle{}
	defer func() {
		for _, h := range open {
			_ = windows.CloseHandle(h)
		}
	}()
	// SeDebugPrivilege: also a process that denies it in its ACL.
	err = withPrivileges(func() error {
		for _, pid := range pids {
			if h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid); err == nil {
				open[pid] = h
			}
		}
		return nil
	}, "SeDebugPrivilege")
	if err != nil {
		return len(pids), err
	}
	again, err := processesOf(sid)
	if err != nil {
		return len(pids), err
	}
	for _, pid := range again {
		if h, ok := open[pid]; ok {
			_ = windows.TerminateProcess(h, 1)
		}
	}
	return len(pids), nil
}

// processesOf are the IDs of the processes of sid.
func processesOf(sid *windows.SID) ([]uint32, error) {
	var list *wtsProcess
	var count uint32
	ok, _, err := procEnumerateProcesses.Call(0, 0, 1, uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&count))) //nolint:gosec // documented Win32 call
	if ok == 0 {
		return nil, fmt.Errorf("list the processes: %w", err)
	}
	defer func() { _, _, _ = procFreeMemory.Call(uintptr(unsafe.Pointer(list))) }() //nolint:gosec // WTS allocated it
	var pids []uint32
	for _, p := range unsafe.Slice(list, count) { //nolint:gosec // the count of Windows
		if p.sid != nil && p.sid.Equals(sid) {
			pids = append(pids, p.pid)
		}
	}
	return pids, nil
}

// withPrivileges runs f on a thread that has the privileges on. The token
// of the process does not change, so git, apply and health do not get them.
func withPrivileges(f func() error, names ...string) error {
	runtime.LockOSThread()
	if err := windows.ImpersonateSelf(windows.SecurityImpersonation); err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("make a token for the thread: %w", err)
	}
	err := enablePrivileges(names)
	if err == nil {
		err = f()
	}
	if rerr := windows.RevertToSelf(); rerr != nil {
		// The thread stays locked, so no other code ever runs on it.
		return errors.Join(err, fmt.Errorf("drop the token of the thread: %w", rerr))
	}
	runtime.UnlockOSThread()
	return err
}

// enablePrivileges turns on privileges in the token of this thread.
func enablePrivileges(names []string) error {
	var t windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, true, &t); err != nil {
		return err
	}
	defer func() { _ = t.Close() }()
	for _, n := range names {
		p, err := windows.UTF16PtrFromString(n)
		if err != nil {
			return err
		}
		tp := windows.Tokenprivileges{PrivilegeCount: 1}
		if err := windows.LookupPrivilegeValue(nil, p, &tp.Privileges[0].Luid); err != nil {
			return err
		}
		tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
		if err := windows.AdjustTokenPrivileges(t, false, &tp, 0, nil, nil); err != nil {
			return fmt.Errorf("enable %s: %w", n, err)
		}
		// AdjustTokenPrivileges also succeeds when the token lacks it.
		have, err := privileges(t)
		if err != nil {
			return err
		}
		if !slices.Contains(have, n) {
			return fmt.Errorf("this process does not have %s", n)
		}
	}
	return nil
}

// RemoveAll removes a folder of an account, also a file in it with an ACL
// that denies it. It does not follow a link out of the folder.
func RemoveAll(path string) error {
	return withPrivileges(func() error { return os.RemoveAll(path) }, "SeBackupPrivilege", "SeRestorePrivilege")
}

// privileges are the names of the privileges of t, enabled or not.
func privileges(t windows.Token) ([]string, error) {
	var n uint32
	err := windows.GetTokenInformation(t, windows.TokenPrivileges, nil, 0, &n)
	if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return nil, fmt.Errorf("read the privileges: %w", err)
	}
	b := make([]byte, n)
	if err := windows.GetTokenInformation(t, windows.TokenPrivileges, &b[0], n, &n); err != nil {
		return nil, fmt.Errorf("read the privileges: %w", err)
	}
	var out []string
	for _, p := range (*windows.Tokenprivileges)(unsafe.Pointer(&b[0])).AllPrivileges() { //nolint:gosec // documented Win32 structure
		name := make([]uint16, 128)
		size := uint32(len(name))                                                                                                                           //nolint:gosec // 128
		ok, _, err := procLookupPrivilegeNameW.Call(0, uintptr(unsafe.Pointer(&p.Luid)), uintptr(unsafe.Pointer(&name[0])), uintptr(unsafe.Pointer(&size))) //nolint:gosec // documented Win32 call
		if ok == 0 {
			return nil, fmt.Errorf("read the name of a privilege: %w", err)
		}
		out = append(out, windows.UTF16ToString(name))
	}
	return out, nil
}

// MkdirFor makes a folder that SYSTEM and Administrators control and the
// account can use: read (and run) it, or with write also change what is in
// it. No other account has access.
func (a *Account) MkdirFor(path string, write bool) error {
	sddl := "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;" + a.SID.String() + ")"
	if write {
		// The low label: a process of low integrity writes nowhere else.
		sddl = "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;" + a.SID.String() + ")S:(ML;OICI;NW;;;LW)"
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	if err := windows.CreateDirectory(name, &sa); err != nil {
		return fmt.Errorf("make %s: %w", path, err)
	}
	return nil
}
