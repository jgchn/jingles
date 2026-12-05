module github.com/jgchn/jingles/adapters/schedule

go 1.27

require (
	github.com/jgchn/jingles/adapterkit v0.0.0
	github.com/robfig/cron/v3 v3.0.1
)

require go.yaml.in/yaml/v3 v3.0.4 // indirect

replace github.com/jgchn/jingles/adapterkit => ../../adapterkit
