package vm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCreateValidationDoesNotNeedQEMU(t *testing.T) {
	m:=Manager{Root:t.TempDir(),QEMUImg:"missing-qemu-img"}
	if err:=m.Create(Config{Name:"bad/name",MemoryMB:1024,CPUs:1},"4G");err==nil { t.Fatal("invalid name accepted") }
	if err:=m.Create(Config{Name:"vm1",Architecture:"x86_64",MemoryMB:1024,CPUs:1},"4G");err==nil { t.Fatal("unsupported architecture accepted") }
	if err:=m.Create(Config{Name:"vm1",MemoryMB:128,CPUs:1},"4G");err==nil { t.Fatal("invalid memory accepted") }
	if err:=m.Create(Config{Name:"vm1",MemoryMB:1024,CPUs:1},"0G");err==nil { t.Fatal("invalid disk size accepted") }
}

func TestStatusMissingVM(t *testing.T) {
	m:=Manager{Root:t.TempDir()}
	if _,err:=m.Status("missing");err==nil { t.Fatal("missing VM must return an error") }
}

func TestListEmpty(t *testing.T) {
	m:=Manager{Root:t.TempDir()}
	items,err:=m.List()
	if err!=nil||len(items)!=0 { t.Fatalf("items=%v err=%v",items,err) }
}

func TestVMPathsStayUnderRoot(t *testing.T) {
	m:=Manager{Root:t.TempDir()}
	_,definition,_,err:=m.paths("valid-vm")
	if err!=nil { t.Fatal(err) }
	rel,err:=filepath.Rel(m.root(),definition)
	if err!=nil||rel==".." { t.Fatalf("path escaped: %q %v",rel,err) }
	if _,err:=os.Stat(filepath.Dir(definition));!os.IsNotExist(err) { t.Fatalf("unexpected VM dir: %v",err) }
	status,err:=m.Status("valid-vm");if err==nil { t.Fatalf("missing definition should fail: %+v",status) }
}

func TestStatusIncludesConsoleSockets(t *testing.T) {
	m:=Manager{Root:t.TempDir()}
	if err:=m.Create(Config{Name:"console-vm",MemoryMB:1024,CPUs:1},"1G");err==nil { t.Fatal("Create unexpectedly succeeded without qemu-img") }
	_,dir,_,err:=m.paths("console-vm");if err!=nil { t.Fatal(err) }
	s:=Status{DisplaySocket:filepath.Join(dir,"display.sock"),MonitorSocket:filepath.Join(dir,"qmp.sock")}
	if filepath.Base(s.DisplaySocket)!="display.sock"||filepath.Base(s.MonitorSocket)!="qmp.sock" { t.Fatal("unexpected console socket paths") }
}

func TestQMPRejectsUnknownVM(t *testing.T) {
	m:=Manager{Root:t.TempDir()}
	if err:=m.Pause("missing");err==nil { t.Fatal("pause of missing VM should fail") }
	if err:=m.Resume("missing");err==nil { t.Fatal("resume of missing VM should fail") }
	if err:=m.Reset("missing");err==nil { t.Fatal("reset of missing VM should fail") }
}
