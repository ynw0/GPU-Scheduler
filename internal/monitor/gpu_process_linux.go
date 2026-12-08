//go:build linux

package monitor

import (
	"bufio"
	"fmt"
	"os"
	"os/user"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"gpu-scheduler/internal/domain"
	"gpu-scheduler/internal/inventory"
)

var dockerCgroupID = regexp.MustCompile(`(?:docker-|/docker/)([0-9a-f]{64})`)

type GPUCompute struct {
	ByContainer   map[string][]string
	HostGPUs      []string
	HostProcesses []domain.HostProcess
}

func (c *LinuxCollector) GPUCompute() (GPUCompute, error) {
	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS {
		return GPUCompute{}, fmt.Errorf("GPU count: %s", nvml.ErrorString(ret))
	}
	byContainer := make(map[string][]string)
	hostSeen := make(map[string]struct{})
	byPID := make(map[int]*domain.HostProcess)
	for index := 0; index < count; index++ {
		device, ret := nvml.DeviceGetHandleByIndex(index)
		if ret != nvml.SUCCESS {
			return GPUCompute{}, fmt.Errorf("GPU %d: %s", index, nvml.ErrorString(ret))
		}
		uuid, ret := device.GetUUID()
		if ret != nvml.SUCCESS {
			return GPUCompute{}, fmt.Errorf("GPU %d UUID", index)
		}
		processes, ret := device.GetComputeRunningProcesses()
		if ret != nvml.SUCCESS {
			return GPUCompute{}, fmt.Errorf("GPU %d processes: %s", index, nvml.ErrorString(ret))
		}
		hostHit := false
		for _, process := range processes {
			if process.Pid == 0 {
				continue
			}
			pid := int(process.Pid)
			containerID := containerIDFromPID(pid)
			if containerID == "" {
				hostHit = true
				item := byPID[pid]
				if item == nil {
					item = &domain.HostProcess{PID: pid, CPUIds: []int{}, GPUs: []domain.HostProcessGPU{}}
					byPID[pid] = item
				}
				item.GPUs = append(item.GPUs, domain.HostProcessGPU{UUID: uuid, MemoryBytes: process.UsedGpuMemory})
				continue
			}
			byContainer[containerID] = appendUnique(byContainer[containerID], uuid)
		}
		if hostHit {
			hostSeen[uuid] = struct{}{}
		}
	}
	host := make([]string, 0, len(hostSeen))
	for uuid := range hostSeen {
		host = append(host, uuid)
	}
	cpuCount := hostCPUCount()
	processes := make([]domain.HostProcess, 0, len(byPID))
	for _, item := range byPID {
		fillHostProcess(item, cpuCount)
		processes = append(processes, *item)
	}
	sort.Slice(processes, func(i, j int) bool { return processes[i].PID < processes[j].PID })
	return GPUCompute{ByContainer: byContainer, HostGPUs: host, HostProcesses: processes}, nil
}

func (c *LinuxCollector) HostProcesses() ([]domain.HostProcess, error) {
	compute, err := c.GPUCompute()
	if err != nil {
		return nil, err
	}
	if compute.HostProcesses == nil {
		return []domain.HostProcess{}, nil
	}
	return compute.HostProcesses, nil
}

// SignalHostProcess 只向当前仍在宿主机上占用 GPU 的进程发信号，避免误杀容器或其他 PID。
func (c *LinuxCollector) SignalHostProcess(pid int, signal syscall.Signal) error {
	processes, err := c.HostProcesses()
	if err != nil {
		return err
	}
	for _, item := range processes {
		if item.PID == pid {
			return syscall.Kill(pid, signal)
		}
	}
	return fmt.Errorf("pid %d 不是宿主机上的 GPU 计算进程", pid)
}

func hostCPUCount() int {
	cpus, err := readCPUCounters("/proc/stat")
	if err != nil {
		return 0
	}
	return len(cpus)
}

func fillHostProcess(item *domain.HostProcess, cpuCount int) {
	item.User = "未知"
	item.Command = fmt.Sprintf("pid %d", item.PID)
	status, err := os.Open(fmt.Sprintf("/proc/%d/status", item.PID))
	if err != nil {
		item.CPUUnbounded = true
		return
	}
	defer status.Close()
	scanner := bufio.NewScanner(status)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "Name:\t"):
			item.Command = strings.TrimPrefix(line, "Name:\t")
		case strings.HasPrefix(line, "Uid:\t"):
			fields := strings.Fields(strings.TrimPrefix(line, "Uid:\t"))
			if len(fields) > 0 {
				if account, lookupErr := user.LookupId(fields[0]); lookupErr == nil {
					item.User = account.Username
				} else {
					item.User = fields[0]
				}
			}
		case strings.HasPrefix(line, "Cpus_allowed_list:\t"):
			ids, parseErr := inventory.ParseCPUList(strings.TrimPrefix(line, "Cpus_allowed_list:\t"))
			if parseErr != nil || cpuCount == 0 || len(ids) >= cpuCount {
				item.CPUUnbounded = true
				item.CPUIds = []int{}
			} else {
				item.CPUIds = ids
			}
		}
	}
	if command := processCommand(item.PID); command != "" {
		item.Command = command
	}
}

func processCommand(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(strings.ReplaceAll(string(data), "\x00", " "))
	if len(text) > 180 {
		return text[:180]
	}
	return text
}

func (c *LinuxCollector) HostOccupiedGPUs() ([]string, error) {
	compute, err := c.GPUCompute()
	if err != nil {
		return nil, err
	}
	return compute.HostGPUs, nil
}

func containerIDFromPID(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return ""
	}
	match := dockerCgroupID.FindStringSubmatch(string(data))
	if len(match) < 2 {
		return ""
	}
	return match[1]
}

func appendUnique(values []string, item string) []string {
	for _, value := range values {
		if value == item {
			return values
		}
	}
	return append(values, item)
}

func MatchContainerID(claimID, processID string) bool {
	claimID = strings.TrimPrefix(claimID, "sha256:")
	if claimID == processID {
		return true
	}
	return strings.HasPrefix(claimID, processID) || strings.HasPrefix(processID, claimID)
}
