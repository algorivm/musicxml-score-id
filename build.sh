#!/bin/bash

# Linux amd64
GOOS=linux GOARCH=amd64 go build -o dist/id_notes-linux-amd64

# Linux arm64
GOOS=linux GOARCH=arm64 go build -o dist/id_notes-linux-arm64

# macOS Intel
GOOS=darwin GOARCH=amd64 go build -o dist/id_notes-macos-amd64

# macOS Apple Silicon
GOOS=darwin GOARCH=arm64 go build -o dist/id_notes-macos-arm64

# Windows amd64
GOOS=windows GOARCH=amd64 go build -o dist/id_notes-windows-amd64.exe
