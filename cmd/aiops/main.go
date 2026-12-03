package main

import (
	"log"

	"voyantia/gateway"
)

func main() {
	log.SetFlags(0)
	if err := gateway.RunCLI(); err != nil {
		log.Fatal(err)
	}
}
