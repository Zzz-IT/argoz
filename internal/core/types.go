package core

type DaemonInfo struct {
	PID        int    `json:"pid"`
	UptimeSec  int64  `json:"uptime_sec"`
	MemBytes   int64  `json:"mem_bytes"`
	Goroutines int    `json:"goroutines"`
	Version    string `json:"version"`
	Nodes      int    `json:"nodes"`
	DataDir    string `json:"data_dir"`
	// LowMemory 是运行期实际生效的低内存状态（含 OOM 降级），
	// 面板据此隐藏自更新开关等与低内存互斥的入口。
	LowMemory bool `json:"low_memory"`
	// MemoryState 区分 normal / config-low / auto-low / oom-degraded，
	// 让面板能显示「为什么是低内存」以及是否已恢复。
	MemoryState string `json:"memory_state,omitempty"`
	// MemoryMode 是配置里的 memory_mode（normal/auto/low），与 MemoryState 对照
	// 可一眼看出「配置 normal 却被降级」这类矛盾。
	MemoryMode string `json:"memory_mode,omitempty"`
	// MemoryEventAt/MemoryEvent 是最近一次降级或恢复的时间与原因。
	// MemoryHighMB 是 cgroup v2 memory.high 当前值（MB，0 表示无上限/未知）。
	MemoryHighMB  int    `json:"memory_high_mb,omitempty"`
	MemoryEventAt string `json:"memory_event_at,omitempty"`
	MemoryEvent   string `json:"memory_event,omitempty"`
}

type UpdateInfo struct {
	Current     string   `json:"current"`
	Latest      string   `json:"latest"`
	HasUpdate   bool     `json:"has_update"`
	PublishedAt string   `json:"published_at"`
	SizeBytes   int64    `json:"size_bytes"`
	Notes       []string `json:"notes"`
}

type UpdateResult struct {
	Replaced  bool   `json:"replaced"`
	Path      string `json:"path"`
	Restarted bool   `json:"restarted"`
	Hint      string `json:"hint"`
}

// DoctorCheck 单项自检结果。
type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok | warn | error
	Detail string `json:"detail"`
	Repair string `json:"repair,omitempty"`
}

// DoctorReport 自检汇总。
type DoctorReport struct {
	Healthy         bool          `json:"healthy"`
	Checks          []DoctorCheck `json:"checks"`
	Summary         string        `json:"summary"`
	MemTotalMB      int           `json:"mem_total_mb"`
	MemAvailableMB  int           `json:"mem_available_mb"`
	LowMemory       bool          `json:"low_memory"`
	CgroupMaxMB     int           `json:"cgroup_max_mb"` // 0 表示无限制或未知
	CgroupCurrentMB int           `json:"cgroup_current_mb"`
	OOMKills        int64         `json:"oom_kills"` // cgroup memory.events 累计
	InodesFree      int64         `json:"inodes_free"`
	InodesTotal     int64         `json:"inodes_total"`
}

// ArtifactStatus 二进制资源状态。
type ArtifactStatus struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Version   string `json:"version"`
	Installed bool   `json:"installed"`
	Healthy   bool   `json:"healthy"`
	Cached    bool   `json:"cached"`
	Size      int64  `json:"size"`
	LastError string `json:"last_error,omitempty"`
}

// NodePatch 面板可修改的字段（空值表示不改）
type NodePatch struct {
	Name       string `json:"name,omitempty"`
	Port       int    `json:"port,omitempty"`
	Path       string `json:"path,omitempty"`
	Credential string `json:"credential,omitempty"`
	Token      string `json:"token,omitempty"`
	Domain     string `json:"domain,omitempty"`
}
