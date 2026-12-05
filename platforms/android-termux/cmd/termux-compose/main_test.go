package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/moby/moby/v2/platforms/android-termux/compose"
)

func TestVMLabHostPort(t *testing.T) {
	tests := []struct {
		name string
		spec string
		want int
		wantErr bool
	}{
		{name:"host and guest TCP",spec:"8080:80",want:8080},
		{name:"host IP TCP",spec:"127.0.0.1:8443:443",want:8443},
		{name:"guest-only port",spec:"80",wantErr:true},
		{name:"privileged host port",spec:"80:80",wantErr:true},
		{name:"port range",spec:"8080-8090:80",wantErr:true},
		{name:"UDP",spec:"8080:80/udp",wantErr:true},
	}
	for _, test := range tests {
		t.Run(test.name,func(t *testing.T){
			got, protocol, err := vmLabHostPort(test.spec)
			if test.wantErr {
				if err == nil { t.Fatalf("expected %q to be rejected",test.spec) }
				return
			}
			if err != nil { t.Fatal(err) }
			if got != test.want { t.Fatalf("host port = %d, want %d",got,test.want) }
			if protocol != "tcp" { t.Fatalf("protocol = %q, want tcp",protocol) }
		})
	}
}

func TestValidateVMLabVolumeSources(t *testing.T) {
	root := t.TempDir()
	share := filepath.Join(root,"umbrel-data")
	project := filepath.Join(share,"app")
	if err := os.MkdirAll(project,0700); err != nil { t.Fatal(err) }
	outside := filepath.Join(root,"private")
	if err := os.MkdirAll(outside,0700); err != nil { t.Fatal(err) }

	inside := &compose.Project{Services:map[string]*compose.Service{
		"web":{Name:"web",Volumes:[]string{filepath.Join(project,"config")+":/config"}},
	}}
	if err := validateVMLabVolumeSources(inside,share,project); err != nil {
		t.Fatalf("expected a bind mount inside Umbrel's data share to pass: %v",err)
	}

	escape := &compose.Project{Services:map[string]*compose.Service{
		"web":{Name:"web",Volumes:[]string{filepath.Join(outside,"secrets")+":/secrets"}},
	}}
	if err := validateVMLabVolumeSources(escape,share,project); err == nil {
		t.Fatal("expected a bind mount outside Umbrel's data share to be rejected")
	}
}

func TestProjectNeedsVMLabWhenAnyServiceNeedsGuestKernelOrAdaptation(t *testing.T) {
	native := &compose.Project{Services:map[string]*compose.Service{
		"web":{Name:"web",Image:"example/web:latest"},
	}}
	if projectNeedsVMLab(native) {
		t.Fatal("native-only project should not start the shared VM Lab")
	}
	mixed := &compose.Project{Services:map[string]*compose.Service{
		"web":{Name:"web",Image:"example/web:latest"},
		"worker":{Name:"worker",Image:"example/worker:latest",Privileged:true},
	}}
	if !projectNeedsVMLab(mixed) {
		t.Fatal("project with a guest-only service must use the shared VM Lab")
	}
}
