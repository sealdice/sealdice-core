package main

import (
	"bufio"
	"fmt"
	"os"
)

func main() {
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		switch input.Text() {
		case "expire":
			fmt.Println("二维码已过期 / QrCode State: CodeExpired")
		case "expire-neo":
			fmt.Println("QR code expired")
		}
	}
}
