package main

import "embed"

//go:embed web/*
var webFS embed.FS

var (
	indexHTML string
	assets    map[string]string
)

func init() {
	b, err := webFS.ReadFile("web/index.html")
	if err != nil {
		panic(err)
	}
	indexHTML = string(b)

	assets = map[string]string{}
	for _, name := range []string{"style.css", "app.js"} {
		c, err := webFS.ReadFile("web/" + name)
		if err != nil {
			panic(err)
		}
		assets[name] = string(c)
	}
}
