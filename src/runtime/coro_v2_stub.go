// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !goexperiment.coro

package runtime

import (
	"internal/profilerecord"
	"unsafe"
)

type coroTask struct{}
type coroPState struct{}
type coroSudog struct{}

func (s *coroSudog) coroTask() *coroTask { return nil }

func coroClearPools()                   {}
func coroDrainP(pp *p)                  {}
func coroUnhostedCount() uint64         { return 0 }
func coroChanWake(sg *sudog, ok bool)   {}
func coroChanCloseWake(head *sudog)     {}
func coroSemaWake(s *sudog)             {}
func coroNotifyWake(s *sudog)           {}
func coroTryWinSelect(t *coroTask) bool { return false }
func coroPrintPanicTrace(gp *g)         {}
func coroCountProfileTasksSTW() int     { return 0 }
func coroRecordProfileSTW(dst []profilerecord.StackRecord, labels []unsafe.Pointer, pcBuf []uintptr) int {
	return 0
}
func coroTracebackAll() {}

//go:nowritebarrier
func coroNetpollWake(taskPtr uintptr) *g { return nil }

//go:nosplit
func coroShouldSuspendDriver(reason waitReason) bool { return false }

//go:nosplit
func coroDriverSuspend() {}

//go:nosplit
func coroDriverResume() {}

func coroDriverOnPark() {}
