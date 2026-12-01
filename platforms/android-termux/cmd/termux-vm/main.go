package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/moby/moby/v2/platforms/android-termux/vm"
)

func main() {
	if len(os.Args)<2 { usage(); os.Exit(2) }
	m:=vm.Manager{}
	switch os.Args[1] {
	case "create":
		f:=flag.NewFlagSet("create",flag.ExitOnError)
		size:=f.String("disk-size","16G","virtual disk size")
		mem:=f.Int("memory",2048,"memory in MiB")
		cpus:=f.Int("cpus",2,"virtual CPUs")
		iso:=f.String("iso","","optional boot ISO path")
		_ = f.Parse(os.Args[2:])
		if f.NArg()!=1 { usage();os.Exit(2) }
		err:=m.Create(vm.Config{Name:f.Arg(0),Architecture:"aarch64",MemoryMB:*mem,CPUs:*cpus,ISO:*iso},*size)
		fail(err);fmt.Println("VM definition and qcow2 disk created.")
	case "start","stop","status","pause","resume","reset":
		if len(os.Args)!=3 { usage();os.Exit(2) }
		var err error
		switch os.Args[1] { case "start":err=m.Start(os.Args[2]);case "stop":err=m.Stop(os.Args[2]);case "status":var s vm.Status;s,err=m.Status(os.Args[2]);if err==nil{b,_:=json.MarshalIndent(s,"","  ");fmt.Println(string(b))};case "pause":err=m.Pause(os.Args[2]);case "resume":err=m.Resume(os.Args[2]);case "reset":err=m.Reset(os.Args[2]) }
		fail(err)
	case "list":
		items,err:=m.List();fail(err);b,_:=json.MarshalIndent(items,"","  ");fmt.Println(string(b))
	default: usage();os.Exit(2)
	}
}
func fail(err error){if err!=nil{fmt.Fprintln(os.Stderr,"termux-vm:",err);os.Exit(1)}}
func usage(){fmt.Fprintln(os.Stderr,"Usage: termux-vm create [--disk-size 16G] [--memory 2048] [--cpus 2] [--iso file.iso] NAME | start NAME | stop NAME | status NAME | pause NAME | resume NAME | reset NAME | list")}
