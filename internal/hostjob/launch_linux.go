//go:build linux

// Package hostjob 在宿主机上启动、停止和读取不经 Docker 的训练进程。
package hostjob

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gpu-scheduler/internal/inventory"
)

type StartRequest struct {
	AttemptID        string
	Command          []string
	WorkingDirectory string
	Environment      map[string]string
	User             string
	CPUIds           []int
	NUMANodes        []int
	GPUUUIDs         []string
	MemoryBytes      uint64
}

type Running struct {
	PID     int
	LogPath string
}

type Status struct {
	Alive    bool `json:"alive"`
	Exited   bool `json:"exited"`
	ExitCode int  `json:"exitCode"`
}

type record struct {
	PID       int    `json:"pid"`
	LogPath   string `json:"logPath"`
	AttemptID string `json:"attemptId"`
}

// Start 以指定 Linux 用户启动命令，并把进程放进本次分配的 cpuset 和内存限制。
func Start(stateDir string, request StartRequest) (Running, error) {
	if len(request.Command) == 0 || !filepath.IsAbs(request.Command[0]) {
		return Running{}, fmt.Errorf("命令的第一项必须是可执行文件的绝对路径")
	}
	if !filepath.IsAbs(request.WorkingDirectory) {
		return Running{}, fmt.Errorf("工作目录必须是绝对路径")
	}
	if strings.TrimSpace(request.User) == "" {
		return Running{}, fmt.Errorf("必须填写主机用户")
	}
	if len(request.CPUIds) == 0 || len(request.NUMANodes) == 0 {
		return Running{}, fmt.Errorf("主机进程缺少 CPU 或 NUMA 绑定")
	}
	account, err := user.Lookup(request.User)
	if err != nil {
		return Running{}, fmt.Errorf("主机用户 %s 不存在", request.User)
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return Running{}, err
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil {
		return Running{}, err
	}
	groups, err := groupIDs(account)
	if err != nil {
		return Running{}, err
	}
	directory := filepath.Join(stateDir, "host-jobs", request.AttemptID)
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return Running{}, err
	}
	logPath := filepath.Join(directory, "stdout.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return Running{}, err
	}
	cmd := exec.Command(request.Command[0], request.Command[1:]...)
	cmd.Dir = request.WorkingDirectory
	cmd.Env = processEnv(account, request)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: groups},
		Setpgid:    true,
	}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return Running{}, fmt.Errorf("启动主机进程: %w", err)
	}
	pid := cmd.Process.Pid
	if err := bindCgroup(request.AttemptID, pid, request.CPUIds, request.NUMANodes, request.MemoryBytes); err != nil {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		logFile.Close()
		return Running{}, err
	}
	encoded, _ := json.Marshal(record{PID: pid, LogPath: logPath, AttemptID: request.AttemptID})
	if err := os.WriteFile(filepath.Join(directory, "process.json"), encoded, 0o640); err != nil {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		logFile.Close()
		return Running{}, err
	}
	exitPath := filepath.Join(directory, "exit")
	go func() {
		waitErr := cmd.Wait()
		code := 0
		if waitErr != nil {
			if exit, ok := waitErr.(*exec.ExitError); ok {
				code = exit.ExitCode()
			} else {
				code = 1
			}
		}
		_ = os.WriteFile(exitPath, []byte(strconv.Itoa(code)), 0o640)
		_ = logFile.Close()
		removeCgroup(request.AttemptID)
	}()
	return Running{PID: pid, LogPath: logPath}, nil
}

func Stop(stateDir string, pid, timeoutSeconds int) error {
	if _, err := loadByPID(stateDir, pid); err != nil {
		return err
	}
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !os.IsNotExist(err) {
		return err
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 10
	}
	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)
	for time.Now().Before(deadline) {
		if !alive(pid) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !os.IsNotExist(err) && alive(pid) {
		return err
	}
	return nil
}

func Signal(stateDir string, pid int, signal syscall.Signal) error {
	if _, err := loadByPID(stateDir, pid); err != nil {
		return err
	}
	if err := syscall.Kill(-pid, signal); err != nil {
		return err
	}
	return nil
}

func Inspect(stateDir string, pid int) (Status, error) {
	item, err := loadByPID(stateDir, pid)
	if err != nil {
		return Status{}, err
	}
	if alive(pid) {
		return Status{Alive: true}, nil
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(item.LogPath), "exit"))
	if err != nil {
		return Status{Exited: true, ExitCode: -1}, nil
	}
	code, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
	if convErr != nil {
		return Status{Exited: true, ExitCode: -1}, nil
	}
	return Status{Exited: true, ExitCode: code}, nil
}

func FollowLog(ctx context.Context, stateDir string, pid int) (io.ReadCloser, error) {
	item, err := loadByPID(stateDir, pid)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(item.LogPath)
	if err != nil {
		return nil, err
	}
	reader, writer := io.Pipe()
	go func() {
		defer file.Close()
		defer writer.Close()
		info, statErr := file.Stat()
		if statErr == nil && info.Size() > 64*1024 {
			_, _ = file.Seek(-64*1024, io.SeekEnd)
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			if _, err := io.WriteString(writer, scanner.Text()+"\n"); err != nil {
				return
			}
		}
		offset, _ := file.Seek(0, io.SeekCurrent)
		buf := make([]byte, 32*1024)
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			n, readErr := file.Read(buf)
			if n > 0 {
				offset += int64(n)
				if _, err := writer.Write(buf[:n]); err != nil {
					return
				}
				continue
			}
			if readErr != nil && readErr != io.EOF {
				return
			}
			time.Sleep(300 * time.Millisecond)
			if _, err := file.Seek(offset, io.SeekStart); err != nil {
				return
			}
		}
	}()
	return reader, nil
}

func processEnv(account *user.User, request StartRequest) []string {
	env := []string{
		"HOME=" + account.HomeDir,
		"USER=" + account.Username,
		"LOGNAME=" + account.Username,
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"CUDA_VISIBLE_DEVICES=" + strings.Join(request.GPUUUIDs, ","),
	}
	for key, value := range request.Environment {
		if key == "CUDA_VISIBLE_DEVICES" || strings.Contains(key, "=") {
			continue
		}
		env = append(env, key+"="+value)
	}
	return env
}

func groupIDs(account *user.User) ([]uint32, error) {
	values, err := account.GroupIds()
	if err != nil {
		return nil, err
	}
	groups := make([]uint32, 0, len(values))
	for _, value := range values {
		id, convErr := strconv.Atoi(value)
		if convErr != nil {
			return nil, convErr
		}
		groups = append(groups, uint32(id))
	}
	return groups, nil
}

func bindCgroup(attempt string, pid int, cpus, numas []int, memory uint64) error {
	cpuset := filepath.Join("/sys/fs/cgroup/cpuset/gpu-scheduler", attempt)
	if err := os.MkdirAll(cpuset, 0o755); err != nil {
		return fmt.Errorf("创建 cpuset: %w", err)
	}
	if err := os.WriteFile(filepath.Join(cpuset, "cpuset.cpus"), []byte(inventory.FormatCPUList(cpus)), 0o644); err != nil {
		return fmt.Errorf("绑定 CPU: %w", err)
	}
	if err := os.WriteFile(filepath.Join(cpuset, "cpuset.mems"), []byte(inventory.FormatCPUList(numas)), 0o644); err != nil {
		return fmt.Errorf("绑定 NUMA: %w", err)
	}
	if err := os.WriteFile(filepath.Join(cpuset, "tasks"), []byte(strconv.Itoa(pid)), 0o644); err != nil {
		return fmt.Errorf("放入 cpuset: %w", err)
	}
	memoryDir := filepath.Join("/sys/fs/cgroup/memory/gpu-scheduler", attempt)
	if err := os.MkdirAll(memoryDir, 0o755); err != nil {
		return fmt.Errorf("创建内存限制: %w", err)
	}
	if memory > 0 {
		if err := os.WriteFile(filepath.Join(memoryDir, "memory.limit_in_bytes"), []byte(strconv.FormatUint(memory, 10)), 0o644); err != nil {
			return fmt.Errorf("设置内存限制: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(memoryDir, "tasks"), []byte(strconv.Itoa(pid)), 0o644); err != nil {
		return fmt.Errorf("放入内存限制: %w", err)
	}
	return nil
}

func removeCgroup(attempt string) {
	_ = os.Remove(filepath.Join("/sys/fs/cgroup/cpuset/gpu-scheduler", attempt, "tasks"))
	_ = os.RemoveAll(filepath.Join("/sys/fs/cgroup/cpuset/gpu-scheduler", attempt))
	_ = os.RemoveAll(filepath.Join("/sys/fs/cgroup/memory/gpu-scheduler", attempt))
}

func loadByPID(stateDir string, pid int) (record, error) {
	root := filepath.Join(stateDir, "host-jobs")
	entries, err := os.ReadDir(root)
	if err != nil {
		return record{}, fmt.Errorf("pid %d 不是调度器发起的主机进程", pid)
	}
	for _, entry := range entries {
		data, readErr := os.ReadFile(filepath.Join(root, entry.Name(), "process.json"))
		if readErr != nil {
			continue
		}
		var item record
		if json.Unmarshal(data, &item) != nil {
			continue
		}
		if item.PID == pid {
			return item, nil
		}
	}
	return record{}, fmt.Errorf("pid %d 不是调度器发起的主机进程", pid)
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil
}
