package config

import _ "embed"

//go:embed config.example.toml
var fullConfigTemplate string

func FullConfigTemplate() string { return fullConfigTemplate }
