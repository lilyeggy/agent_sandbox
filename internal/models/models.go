package models

type Spec struct {
	Name  string
	VCPU  int
	MemMB int
	Kind  string // "cpu" | "gpu"
}

var Specs = map[string]Spec{
	"cpu.small":  {Name: "cpu.small", VCPU: 1, MemMB: 512, Kind: "cpu"},
	"cpu.large":  {Name: "cpu.large", VCPU: 2, MemMB: 2048, Kind: "cpu"},
	"gpu.render": {Name: "gpu.render", VCPU: 8, MemMB: 16384, Kind: "gpu"},
}

const DefaultSpec = "cpu.small"
