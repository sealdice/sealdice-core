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
		case "expire-yogurt":
			fmt.Println("19:33:26 DEBUG o.n.a.Bot 二维码状态：CODE_EXPIRED (17)")
			fmt.Println("Uncaught Kotlin exception:")
			fmt.Fprintln(os.Stderr, "kotlin.IllegalStateException: 二维码已过期")
			fmt.Fprintln(os.Stderr, "at 0   yogurt                              0xa4845a           kfun:org.ntqqrev.acidify.$qrCodeLoginInternalCOROUTINE$4.invokeSuspend#internal + 7498")
			fmt.Fprintln(os.Stderr, "at 1   yogurt                              0x67171f           kfun:kotlin.coroutines.native.internal.BaseContinuationImpl#resumeWith(kotlin.Result<kotlin.Any?>){} + 223")
			fmt.Fprintln(os.Stderr, "... and 14 more common stack frames skipped")
		case "expire-yogurt-exit":
			fmt.Println("19:33:26 DEBUG o.n.a.Bot 二维码状态：CODE_EXPIRED (17)")
			fmt.Println("Uncaught Kotlin exception:")
			fmt.Fprintln(os.Stderr, "kotlin.IllegalStateException: 二维码已过期")
			fmt.Fprintln(os.Stderr, "at 0   yogurt                              0xa4845a           kfun:org.ntqqrev.acidify.$qrCodeLoginInternalCOROUTINE$4.invokeSuspend#internal + 7498")
			fmt.Fprintln(os.Stderr, "... and 14 more common stack frames skipped")
			os.Exit(1)
		case "expire-yogurt-stderr-only":
			fmt.Fprintln(os.Stderr, "kotlin.IllegalStateException: 二维码已过期")
			fmt.Fprintln(os.Stderr, "at 0   yogurt                              0xa4845a           kfun:org.ntqqrev.acidify.$qrCodeLoginInternalCOROUTINE$4.invokeSuspend#internal + 7498")
			fmt.Fprintln(os.Stderr, "... and 14 more common stack frames skipped")
		case "stderr-error":
			fmt.Fprintln(os.Stderr, "real stderr failure line 1")
			fmt.Fprintln(os.Stderr, "real stderr failure line 2")
		}
	}
}
