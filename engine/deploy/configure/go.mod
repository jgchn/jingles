module github.com/jgchn/jingles/engine/deploy/configure

go 1.27

require (
	github.com/jgchn/jingles/adapterkit v0.0.0
	github.com/jgchn/jingles/adapters/github v0.0.0
	github.com/jgchn/jingles/adapters/jingles v0.0.0
	github.com/jgchn/jingles/adapters/schedule v0.0.0
	github.com/jgchn/jingles/adapters/slack v0.0.0
	github.com/jgchn/jingles/engine v0.0.0
	go.yaml.in/yaml/v3 v3.0.4
)

require (
	cel.dev/cel-go v0.32.0 // indirect
	cel.dev/expr v0.25.1 // indirect
	github.com/antlr4-go/antlr/v4 v4.13.1 // indirect
	github.com/robfig/cron/v3 v3.0.1 // indirect
	github.com/vektah/gqlparser/v2 v2.5.27 // indirect
	golang.org/x/exp v0.0.0-20240823005443-9b4947da3948 // indirect
	golang.org/x/text v0.40.0 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20240826202546-f6391c0de4c7 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20240826202546-f6391c0de4c7 // indirect
	google.golang.org/protobuf v1.36.12-0.20260120151049-f2248ac996af // indirect
)

replace (
	github.com/jgchn/jingles/adapterkit => ../../../adapterkit
	github.com/jgchn/jingles/adapters/github => ../../../adapters/github
	github.com/jgchn/jingles/adapters/jingles => ../../../adapters/jingles
	github.com/jgchn/jingles/adapters/schedule => ../../../adapters/schedule
	github.com/jgchn/jingles/adapters/slack => ../../../adapters/slack
	github.com/jgchn/jingles/engine => ../..
)
