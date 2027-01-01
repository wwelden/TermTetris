package main

import (
	"bytes"
	"fmt"
	"os"

	"golang.org/x/term"

	"termtetris/Objects"
)

func newGame(width, height int) *Objects.Game {
	return &Objects.Game{
		DrawBuffer: new(bytes.Buffer),
		GameBoard: &Objects.Board{
			Width:  width,
			Height: height,
			Brd:    make([][]byte, height),
		},
	}
}

func main() {
	if !term.IsTerminal(int(os.Stdout.Fd())) {
		fmt.Fprintln(os.Stderr, "termtetris: standard output must be a terminal")
		os.Exit(1)
	}
	game := newGame(12, 22)
	if err := game.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "termtetris:", err)
		os.Exit(1)
	}
}
