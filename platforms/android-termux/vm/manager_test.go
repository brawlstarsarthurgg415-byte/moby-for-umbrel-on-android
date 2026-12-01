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
}
