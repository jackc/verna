package systemd

import (
	"bytes"
	"strings"
	"text/template"
)

type UnitConfig struct {
	AppName  string
	User     string
	Group    string
	RootDir  string
	ExecPath string // relative path to executable within artifact dir (e.g. "bin/myapp")
	ExecArgs []string
}

func (c UnitConfig) ExecArgsSuffix() string {
	if len(c.ExecArgs) == 0 {
		return ""
	}
	return " " + strings.Join(c.ExecArgs, " ")
}

var templateUnitTmpl = template.Must(template.New("unit").Parse(`[Unit]
Description={{.AppName}} (%i)
After=network.target
StartLimitIntervalSec=0

[Service]
Type=exec
User={{.User}}
Group={{.Group}}
WorkingDirectory={{.RootDir}}/apps/{{.AppName}}/slots/%i
EnvironmentFile={{.RootDir}}/apps/{{.AppName}}/slots/%i/.verna/env/runtime.env
ExecStart={{.RootDir}}/apps/{{.AppName}}/slots/%i/{{.ExecPath}}{{.ExecArgsSuffix}}
Environment=VERNA_APP={{.AppName}}
Environment=VERNA_SLOT=%i
Restart=always
RestartSec=2
TimeoutStopSec=30
SyslogIdentifier={{.AppName}}-%i

# Resources
LimitNOFILE=65536
TasksMax=4096

# Sandboxing
NoNewPrivileges=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectSystem=strict
ProtectHome=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
ProtectProc=invisible
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
RemoveIPC=yes
CapabilityBoundingSet=
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM
SystemCallArchitectures=native
UMask=0077
ReadWritePaths={{.RootDir}}/apps/{{.AppName}}/shared

[Install]
WantedBy=multi-user.target
`))

func GenerateTemplateUnit(cfg UnitConfig) (string, error) {
	var buf bytes.Buffer
	if err := templateUnitTmpl.Execute(&buf, cfg); err != nil {
		return "", err
	}
	return buf.String(), nil
}
