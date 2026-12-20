//nolint:testpackage // Exercise both formatting engines and the real repeat resource guards.
package dice

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestInlineScriptRepeatIsolatesPersistentState(t *testing.T) {
	for _, engine := range []struct {
		name string
		fn   func(*MsgContext, string) (string, error)
	}{
		{name: "V1", fn: DiceFormatV1},
		{name: "V2", fn: DiceFormatV2},
	} {
		for _, scenario := range []struct {
			name     string
			repeat   string
			want     string
			finalVar string
		}{
			{
				name:     "independent",
				repeat:   `3#{% $gCount = $gCount + 1; $gCount %}`,
				want:     "222",
				finalVar: "1",
			},
			{
				name:     "continuous",
				repeat:   `3#{$gCount = $gCount + 1; $gCount}`,
				want:     "234",
				finalVar: "4",
			},
		} {
			t.Run(engine.name+"/"+scenario.name, func(t *testing.T) {
				_, ctx := newScriptRepeatTestContext(t)
				run := func(input, want string) {
					t.Helper()
					got, err := engine.fn(ctx, input)
					if err != nil {
						t.Fatalf("format %q: unexpected error: %v", input, err)
					}
					if got != want {
						t.Fatalf("format %q = %q, want %q", input, got, want)
					}
				}
				if _, err := engine.fn(ctx, `{$gCount = 1}`); err != nil {
					t.Fatalf("initialize persistent repeat state: %v", err)
				}
				run(scenario.repeat, scenario.want)
				run(`{$gCount}`, scenario.finalVar)
			})
		}
	}
}

func TestInlineScriptRepeatIsolatesMutableAliases(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		repeat    string
		want      string
		finalList string
		finalVar  string
	}{
		{
			name:      "independent",
			repeat:    `3#{% $tB.push(2); $tD['items'].push(2); $gCount = $gCount + 1; $tA.len() + $tD['items'].len() + $gCount %}`,
			want:      "666",
			finalList: "1",
			finalVar:  "1",
		},
		{
			name:      "continuous",
			repeat:    `3#{$tB.push(2); $tD['items'].push(2); $gCount = $gCount + 1; $tA.len() + $tD['items'].len() + $gCount}`,
			want:      "6912",
			finalList: "4",
			finalVar:  "4",
		},
	} {
		t.Run("V2/"+scenario.name, func(t *testing.T) {
			_, ctx := newScriptRepeatTestContext(t)
			run := func(input, want string) {
				t.Helper()
				got, err := DiceFormatV2(ctx, input)
				if err != nil {
					t.Fatalf("format %q: unexpected error: %v", input, err)
				}
				if got != want {
					t.Fatalf("format %q = %q, want %q", input, got, want)
				}
			}
			if _, err := DiceFormatV2(ctx, `{$tA = [1]; $tB = $tA; $tD = {'items': [1]}; $gCount = 1}`); err != nil {
				t.Fatalf("initialize mutable repeat state: %v", err)
			}
			run(scenario.repeat, scenario.want)
			run(`{$tA.len()}`, scenario.finalList)
			run(`{$tD['items'].len()}`, scenario.finalList)
			run(`{$gCount}`, scenario.finalVar)
		})
	}
}

// A repeated body must be evaluated once per output, not evaluated once and
// copied. The random source advances even though script variables are isolated.
func TestInlineScriptRepeatIndependentAdvancesRandomSourcePerRun(t *testing.T) {
	const (
		rounds = 12
		seed   = 20261220
	)
	for _, engine := range []struct {
		name string
		fn   func(*MsgContext, string) (string, error)
	}{
		{name: "V1", fn: DiceFormatV1},
		{name: "V2", fn: DiceFormatV2},
	} {
		t.Run(engine.name, func(t *testing.T) {
			_, ctx := newScriptRepeatTestContext(t)
			_, refCtx := newScriptRepeatTestContext(t)
			ctx.diceRandSrc = newPCGDiceSource(seed)
			refCtx.diceRandSrc = newPCGDiceSource(seed)

			got, err := engine.fn(ctx, strconv.Itoa(rounds)+`#{% 1d6 %}`)
			if err != nil {
				t.Fatalf("format independent dice rolls: %v", err)
			}
			var want strings.Builder
			for range rounds {
				roll, rollErr := engine.fn(refCtx, `{1d6}`)
				if rollErr != nil {
					t.Fatalf("format reference dice roll: %v", rollErr)
				}
				want.WriteString(roll)
			}
			if got != want.String() {
				t.Fatalf("independent rolls = %q, want sequential rolls %q", got, want.String())
			}
			if len([]rune(got)) != rounds {
				t.Fatalf("independent rolls produced %d values (%q), want %d", len([]rune(got)), got, rounds)
			}
			// Guard the seed used by this test: a sequence of identical values
			// would not detect an implementation that evaluated once and copied.
			allSame := true
			for i := 1; i < len(got); i++ {
				if got[i] != got[0] {
					allSame = false
					break
				}
			}
			if allSame {
				t.Fatalf("test seed produced identical rolls %q; choose another seed", got)
			}
		})
	}
}

func TestInlineScriptRepeatOutputBudget(t *testing.T) {
	_, ctx := newScriptRepeatTestContext(t)
	for _, independent := range []bool{false, true} {
		name := "continuous"
		if independent {
			name = "independent"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1, 0)
			budget := newInlineScriptRepeatBudget(func() time.Time { return now }, time.Second, 3)
			calls := 0
			eval := func(*MsgContext, string) (string, error) {
				calls++
				return "ab", nil
			}
			var got string
			var err error
			if independent {
				got, err = repeatInlineScriptIndependently(ctx, "", 3, eval, budget)
			} else {
				got, err = repeatInlineScriptContinuously(ctx, "", 3, eval, budget)
			}
			if !errors.Is(err, errInlineScriptRepeatOutputMax) {
				t.Fatalf("error = %v, want output budget error", err)
			}
			if got != "ab" {
				t.Fatalf("partial output = %q, want %q", got, "ab")
			}
			if calls != 2 {
				t.Fatalf("evaluator called %d times, want 2", calls)
			}
		})
	}
}

func TestInlineScriptRepeatTimeBudget(t *testing.T) {
	_, ctx := newScriptRepeatTestContext(t)
	for _, independent := range []bool{false, true} {
		name := "continuous"
		if independent {
			name = "independent"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1, 0)
			budget := newInlineScriptRepeatBudget(func() time.Time { return now }, time.Second, 100)
			calls := 0
			eval := func(*MsgContext, string) (string, error) {
				calls++
				now = now.Add(600 * time.Millisecond)
				return "x", nil
			}
			var got string
			var err error
			if independent {
				got, err = repeatInlineScriptIndependently(ctx, "", 5, eval, budget)
			} else {
				got, err = repeatInlineScriptContinuously(ctx, "", 5, eval, budget)
			}
			if !errors.Is(err, errInlineScriptRepeatTimeout) {
				t.Fatalf("error = %v, want timeout error", err)
			}
			if got != "xx" {
				t.Fatalf("partial output = %q, want %q", got, "xx")
			}
			if calls != 2 {
				t.Fatalf("evaluator called %d times, want 2", calls)
			}
		})
	}
}

func TestInlineScriptRepeatRejectsWhenConcurrencyLimitIsReached(t *testing.T) {
	_, ctx := newScriptRepeatTestContext(t)
	releases := make([]func(), 0, inlineScriptRepeatMaxConcurrent)
	for range inlineScriptRepeatMaxConcurrent {
		release, err := acquireInlineScriptRepeatSlot()
		if err != nil {
			t.Fatalf("fill repeat slot: %v", err)
		}
		releases = append(releases, release)
	}
	released := false
	defer func() {
		if !released {
			for _, release := range releases {
				release()
			}
		}
	}()

	evaled := false
	eval := func(*MsgContext, string) (string, error) {
		evaled = true
		return "", nil
	}
	now := time.Unix(1, 0)
	newBudget := func() *inlineScriptRepeatBudget {
		return newInlineScriptRepeatBudget(func() time.Time { return now }, time.Second, 100)
	}
	if _, err := repeatInlineScriptContinuously(ctx, "", 1, eval, newBudget()); !errors.Is(err, errInlineScriptRepeatBusy) {
		t.Fatalf("continuous error = %v, want busy error", err)
	}
	if _, err := repeatInlineScriptIndependently(ctx, "", 1, eval, newBudget()); !errors.Is(err, errInlineScriptRepeatBusy) {
		t.Fatalf("independent error = %v, want busy error", err)
	}
	if evaled {
		t.Fatal("evaluator ran while all repeat slots were occupied")
	}

	for _, release := range releases {
		release()
	}
	released = true
	release, err := acquireInlineScriptRepeatSlot()
	if err != nil {
		t.Fatalf("repeat slot was not released: %v", err)
	}
	release()
}

func TestMaxDeckDrawCountConcurrentAccess(t *testing.T) {
	d := &Dice{}
	const iterations = 1000
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(1); i <= iterations; i++ {
			d.SetMaxDeckDrawCount(i)
			_ = d.ConfigSnapshot()
		}
	}()
	for range iterations {
		if got := d.GetMaxDeckDrawCount(); got <= 0 {
			t.Fatalf("GetMaxDeckDrawCount() = %d, want positive value", got)
		}
	}
	wg.Wait()
	if got := d.GetMaxDeckDrawCount(); got != iterations {
		t.Fatalf("final MaxDeckDrawCount = %d, want %d", got, iterations)
	}
}

func TestConfigSnapshotVersionRejectsOverlappingUpdate(t *testing.T) {
	d := &Dice{}
	d.Config = Config{MaxDeckDrawCount: 12, MaxExecuteTime: 5}
	base, version := d.ConfigSnapshotWithVersion()
	candidate := base
	candidate.MaxExecuteTime = 7

	// 模拟旧接口在 V2 准备候选配置期间写入牌堆上限。
	d.SetMaxDeckDrawCount(23)
	if d.ReplaceConfigIfVersion(candidate, version) {
		t.Fatal("stale full-config candidate replaced a newer configuration")
	}
	if got := d.GetMaxDeckDrawCount(); got != 23 {
		t.Fatalf("MaxDeckDrawCount after rejected publish = %d, want 23", got)
	}

	latest, latestVersion := d.ConfigSnapshotWithVersion()
	latest.MaxExecuteTime = 7
	if !d.ReplaceConfigIfVersion(latest, latestVersion) {
		t.Fatal("candidate based on the latest snapshot was not published")
	}
	if got := d.GetMaxDeckDrawCount(); got != 23 || d.Config.MaxExecuteTime != 7 {
		t.Fatalf("merged config has MaxDeckDrawCount=%d MaxExecuteTime=%d, want 23 and 7",
			got, d.Config.MaxExecuteTime)
	}
}
