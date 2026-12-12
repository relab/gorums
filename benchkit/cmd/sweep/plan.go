package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// planFile is the file in a run directory that records the run plan.
const planFile = "plan.json"

// runPlan is what a run was launched with: the label and the sweep dimensions,
// which name the expected runs, and the size of the host pool. verify reads it
// to know which runs to expect.
type runPlan struct {
	Label       string    `json:"label"`
	Nodes       []int     `json:"nodes"`
	Workers     []int     `json:"workers"`
	Payloads    []int     `json:"payloads"`
	Rates       []int     `json:"rates"`
	SendQueues  []int     `json:"send_queues,omitempty"`
	RecvQueues  []int     `json:"recv_queues,omitempty"`
	Benchmarks  []string  `json:"benchmarks"`
	StreamModes []string  `json:"stream_modes"`
	Dims        []planDim `json:"dims,omitempty"`
	Reps        int       `json:"reps"`
	Hosts       int       `json:"hosts"` // benchmark hosts in the pool
}

// planDim is a custom sweep dimension of a run plan.
type planDim struct {
	Name   string   `json:"name"`
	Values []string `json:"values"`
}

// newRunPlan returns the plan of a run with the given label and dimensions on
// a pool of hosts benchmark hosts.
func newRunPlan(label string, sc sweepConfig, hosts int) runPlan {
	p := runPlan{
		Label:       label,
		Nodes:       sc.numNodes,
		Workers:     sc.workers,
		Payloads:    sc.payloads,
		Rates:       sc.rates,
		SendQueues:  sc.sendQueues,
		RecvQueues:  sc.recvQueues,
		Benchmarks:  sc.benchmarks,
		StreamModes: sc.streamModes,
		Reps:        sc.reps,
		Hosts:       hosts,
	}
	for _, dim := range sc.dims {
		p.Dims = append(p.Dims, planDim{Name: dim.name, Values: dim.values})
	}
	return p
}

// sweepConfig returns the sweep dimensions of p.
func (p runPlan) sweepConfig() sweepConfig {
	sc := sweepConfig{
		numNodes:    p.Nodes,
		workers:     p.Workers,
		payloads:    p.Payloads,
		rates:       p.Rates,
		sendQueues:  p.SendQueues,
		recvQueues:  p.RecvQueues,
		benchmarks:  p.Benchmarks,
		streamModes: p.StreamModes,
		reps:        p.Reps,
	}
	for _, dim := range p.Dims {
		sc.dims = append(sc.dims, dimDecl{name: dim.Name, values: dim.Values})
	}
	return sc
}

// writeRunPlan writes p to the plan file in dir.
func writeRunPlan(dir string, p runPlan) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, planFile), append(data, '\n'), 0o644)
}

// readRunPlan reads the plan file in dir.
func readRunPlan(dir string) (runPlan, error) {
	data, err := os.ReadFile(filepath.Join(dir, planFile))
	if err != nil {
		return runPlan{}, err
	}
	var p runPlan
	if err := json.Unmarshal(data, &p); err != nil {
		return runPlan{}, fmt.Errorf("read %s: %w", filepath.Join(dir, planFile), err)
	}
	if p.Hosts <= 0 {
		return runPlan{}, fmt.Errorf("read %s: hosts must be positive, got %d", filepath.Join(dir, planFile), p.Hosts)
	}
	return p, nil
}
