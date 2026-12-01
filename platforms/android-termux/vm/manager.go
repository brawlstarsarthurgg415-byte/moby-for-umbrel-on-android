// Package vm manages unprivileged QEMU system-emulation VMs for Termux.
package vm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"net"
	"bufio"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	Name string `json:"name"`
	Architecture string `json:"architecture"`
	Disk string `json:"disk"`
	ISO string `json:"iso,omitempty"`
	MemoryMB int `json:"memory_mb"`
	CPUs int `json:"cpus"`
}

type Status struct {
	Config Config `json:"config"`
	Running bool `json:"running"`
	PID int `json:"pid,omitempty"`
	Log string `json:"log"`
	DisplaySocket string `json:"display_socket"`
	MonitorSocket string `json:"monitor_socket"`
}

type Manager struct {
	Root string
	QEMU string
	QEMUImg string
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$`)

func (m Manager) root() string {
	if m.Root != "" { return m.Root }
	return filepath.Join(os.Getenv("HOME"), ".local", "share", "termux-vm")
}

func (m Manager) qemu() string {
	if m.QEMU != "" { return m.QEMU }
	return "qemu-system-aarch64"
}

func (m Manager) qemuImg() string {
	if m.QEMUImg != "" { return m.QEMUImg }
	return "qemu-img"
}

func (m Manager) paths(name string) (string,string,string,error) {
	if !validName.MatchString(name) { return "","","",fmt.Errorf("invalid VM name %q",name) }
	dir:=filepath.Join(m.root(),"vms",name)
	return dir,filepath.Join(dir,"vm.json"),filepath.Join(dir,"qemu.pid"),nil
}

// Create creates a qcow2 disk and VM definition. It never overwrites an existing VM.
func (m Manager) Create(c Config, diskSize string) error {
	if c.Name=="" { return errors.New("VM name is required") }
	if c.Architecture=="" { c.Architecture="aarch64" }
	if c.Architecture!="aarch64" { return errors.New("this initial Termux VM backend supports aarch64 guests only") }
	if c.MemoryMB<256 || c.MemoryMB>32768 { return errors.New("memory must be between 256 and 32768 MiB") }
	if c.CPUs<1 || c.CPUs>8 { return errors.New("vCPU count must be between 1 and 8") }
	if diskSize=="" { diskSize="16G" }
	if !regexp.MustCompile(`^[1-9][0-9]*(M|G|T)$`).MatchString(strings.ToUpper(diskSize)) { return errors.New("disk size must look like 4G, 512M or 1T") }
	dir,definition,_,err:=m.paths(c.Name); if err!=nil{return err}
	if _,err=os.Stat(dir); err==nil{return fmt.Errorf("VM %q already exists",c.Name)} else if !os.IsNotExist(err){return err}
	if err=os.MkdirAll(dir,0700);err!=nil{return err}
	ok:=false
	defer func(){if !ok {_=os.RemoveAll(dir)}}()
	disk:=filepath.Join(dir,"disk.qcow2")
	img,err:=exec.LookPath(m.qemuImg()); if err!=nil{return fmt.Errorf("qemu-img is unavailable; install a Termux QEMU package first: %w",err)}
	out,err:=exec.Command(img,"create","-f","qcow2",disk,strings.ToUpper(diskSize)).CombinedOutput()
	if err!=nil{return fmt.Errorf("qemu-img create failed: %w: %s",err,strings.TrimSpace(string(out)))}
	c.Disk=disk
	if c.ISO!="" { c.ISO,err=filepath.Abs(c.ISO);if err!=nil{return err};if fi,e:=os.Stat(c.ISO);e!=nil||fi.IsDir(){return fmt.Errorf("ISO not found or not a file: %s",c.ISO)} }
	b,err:=json.MarshalIndent(c,"","  ");if err!=nil{return err}
	if err=os.WriteFile(definition,b,0600);err!=nil{return err}
	ok=true
	return nil
}

func (m Manager) read(name string)(Config,string,string,error){
	dir,definition,pid,err:=m.paths(name);if err!=nil{return Config{},"","",err}
	b,err:=os.ReadFile(definition);if err!=nil{return Config{},"","",err}
	var c Config;if err=json.Unmarshal(b,&c);err!=nil{return c,"","",err}
	return c,dir,pid,nil
}

func processAlive(pid int, binary string) bool {
	if pid<=0{return false}
	b,err:=os.ReadFile(filepath.Join("/proc",strconv.Itoa(pid),"cmdline"));if err!=nil{return false}
	return strings.Contains(string(b),filepath.Base(binary))
}

// Start launches QEMU with software emulation. It deliberately does not assume /dev/kvm is accessible.
func (m Manager) Start(name string) error {
	c,dir,pidFile,err:=m.read(name);if err!=nil{return err}
	if pidBytes,e:=os.ReadFile(pidFile);e==nil { if pid,nerr:=strconv.Atoi(strings.TrimSpace(string(pidBytes)));nerr==nil&&processAlive(pid,m.qemu()){return fmt.Errorf("VM %q is already running (PID %d)",name,pid)} }
	bin,err:=exec.LookPath(m.qemu());if err!=nil{return fmt.Errorf("%s is unavailable; install a QEMU system-emulator package in Termux: %w",m.qemu(),err)}
	if fi,e:=os.Stat(c.Disk);e!=nil||fi.IsDir(){return errors.New("VM disk image is missing")}
	displaySocket:=filepath.Join(dir,"display.sock")
	monitorSocket:=filepath.Join(dir,"monitor.sock")
	qmpSocket:=filepath.Join(dir,"qmp.sock")
	_ = os.Remove(displaySocket); _ = os.Remove(monitorSocket); _ = os.Remove(qmpSocket)
	args:=[]string{"-machine","virt","-cpu","max","-accel","tcg","-m",strconv.Itoa(c.MemoryMB),"-smp",strconv.Itoa(c.CPUs),"-drive","file="+c.Disk+",if=virtio,format=qcow2","-netdev","user,id=net0","-device","virtio-net-device,netdev=net0","-display","none","-vnc","unix:"+displaySocket,"-serial","file:"+filepath.Join(dir,"console.log"),"-monitor","unix:"+monitorSocket+",server=on,wait=off","-qmp","unix:"+qmpSocket+",server=on,wait=off"}
	if c.ISO!="" { args=append(args,"-cdrom",c.ISO,"-boot","order=d") }
	logFile,err:=os.OpenFile(filepath.Join(dir,"qemu.log"),os.O_CREATE|os.O_APPEND|os.O_WRONLY,0600);if err!=nil{return err}
	cmd:=exec.Command(bin,args...)
	cmd.Stdout=logFile;cmd.Stderr=logFile
	cmd.SysProcAttr=&syscall.SysProcAttr{Setsid:true}
	if err=cmd.Start();err!=nil{logFile.Close();return fmt.Errorf("start QEMU: %w",err)}
	_ = logFile.Close()
	if err=os.WriteFile(pidFile,[]byte(strconv.Itoa(cmd.Process.Pid)+"\n"),0600);err!=nil{_ = cmd.Process.Kill();return err}
	_ = cmd.Process.Release()
	time.Sleep(300*time.Millisecond)
	if !processAlive(cmd.Process.Pid,bin){_ = os.Remove(pidFile);return fmt.Errorf("QEMU exited during startup; inspect %s",filepath.Join(dir,"qemu.log"))}
	return nil
}

func (m Manager) Stop(name string) error {
	_,_,pidFile,err:=m.paths(name);if err!=nil{return err}
	b,err:=os.ReadFile(pidFile);if os.IsNotExist(err){return fmt.Errorf("VM %q is not running",name)};if err!=nil{return err}
	pid,err:=strconv.Atoi(strings.TrimSpace(string(b)));if err!=nil{return err}
	if !processAlive(pid,m.qemu()){_ = os.Remove(pidFile);return fmt.Errorf("VM %q is not running",name)}
	p,err:=os.FindProcess(pid);if err!=nil{return err}
	if err=p.Signal(syscall.SIGTERM);err!=nil{return err}
	deadline:=time.Now().Add(10*time.Second)
	for time.Now().Before(deadline){if !processAlive(pid,m.qemu()){_ = os.Remove(pidFile);return nil};time.Sleep(200*time.Millisecond)}
	if processAlive(pid,m.qemu()){_ = p.Kill()}
	_ = os.Remove(pidFile)
	return nil
}

func (m Manager) Status(name string)(Status,error){
	c,dir,pidFile,err:=m.read(name);if err!=nil{return Status{},err}
	s:=Status{Config:c,Log:filepath.Join(dir,"qemu.log"),DisplaySocket:filepath.Join(dir,"display.sock"),MonitorSocket:filepath.Join(dir,"qmp.sock")}
	if b,e:=os.ReadFile(pidFile);e==nil{if pid,nerr:=strconv.Atoi(strings.TrimSpace(string(b)));nerr==nil&&processAlive(pid,m.qemu()){s.Running=true;s.PID=pid}else{_ = os.Remove(pidFile)}}
	return s,nil
}

func (m Manager) List()([]Status,error){
	base:=filepath.Join(m.root(),"vms");entries,err:=os.ReadDir(base);if os.IsNotExist(err){return []Status{},nil};if err!=nil{return nil,err}
	out:=make([]Status,0,len(entries))
	for _,e:=range entries{if !e.IsDir(){continue};s,err:=m.Status(e.Name());if err!=nil{continue};out=append(out,s)}
	return out,nil
}


// qmp sends one QMP command to a running VM and checks the response.
func (m Manager) qmp(name, command string) error {
	_,dir,pidFile,err:=m.paths(name);if err!=nil{return err}
	b,err:=os.ReadFile(pidFile);if err!=nil{return fmt.Errorf("VM %q is not running",name)}
	pid,err:=strconv.Atoi(strings.TrimSpace(string(b)));if err!=nil||!processAlive(pid,m.qemu()){return fmt.Errorf("VM %q is not running",name)}
	conn,err:=net.DialTimeout("unix",filepath.Join(dir,"qmp.sock"),2*time.Second);if err!=nil{return fmt.Errorf("connect QMP: %w",err)}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3*time.Second))
	reader:=bufio.NewReader(conn)
	if _,err=reader.ReadString('\n');err!=nil{return fmt.Errorf("read QMP greeting: %w",err)}
	enc:=json.NewEncoder(conn)
	if err=enc.Encode(map[string]any{"execute":"qmp_capabilities"});err!=nil{return err}
	if _,err=reader.ReadString('\n');err!=nil{return fmt.Errorf("enable QMP: %w",err)}
	if err=enc.Encode(map[string]string{"execute":command});err!=nil{return err}
	line,err:=reader.ReadString('\n');if err!=nil{return fmt.Errorf("read QMP response: %w",err)}
	var response map[string]any
	if err=json.Unmarshal([]byte(line),&response);err!=nil{return err}
	if qerr,ok:=response["error"];ok{return fmt.Errorf("QMP %s failed: %v",command,qerr)}
	return nil
}

func (m Manager) Pause(name string) error { return m.qmp(name,"stop") }
func (m Manager) Resume(name string) error { return m.qmp(name,"cont") }
func (m Manager) Reset(name string) error { return m.qmp(name,"system_reset") }
