package suite_init

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
)

type SynchronizedSuiteCallbacksData struct {
	synchronizedBeforeSuiteNode1FuncWithReturnValue func() []byte
	synchronizedBeforeSuiteAllNodesFuncs            []func(context.Context, []byte)

	synchronizedAfterSuiteNode1Funcs []func(context.Context)
}

func NewSynchronizedSuiteCallbacksData() *SynchronizedSuiteCallbacksData {
	data := &SynchronizedSuiteCallbacksData{}

	SynchronizedBeforeSuite(func(_ SpecContext) []byte {
		if data.synchronizedBeforeSuiteNode1FuncWithReturnValue != nil {
			return data.synchronizedBeforeSuiteNode1FuncWithReturnValue()
		} else {
			return nil
		}
	}, func(ctx SpecContext, d []byte) {
		for _, f := range data.synchronizedBeforeSuiteAllNodesFuncs {
			f(ctx, d)
		}
	})

	SynchronizedAfterSuite(func(_ SpecContext) {}, func(ctx SpecContext) {
		for _, f := range data.synchronizedAfterSuiteNode1Funcs {
			f(ctx)
		}
	})

	return data
}

func (data *SynchronizedSuiteCallbacksData) AppendSynchronizedBeforeSuiteAllNodesFunc(f func(context.Context, []byte)) bool {
	data.synchronizedBeforeSuiteAllNodesFuncs = append(data.synchronizedBeforeSuiteAllNodesFuncs, f)
	return true
}

func (data *SynchronizedSuiteCallbacksData) SetSynchronizedBeforeSuiteNode1FuncWithReturnValue(f func() []byte) bool {
	if data.synchronizedBeforeSuiteNode1FuncWithReturnValue != nil {
		panic("You may only call SetSynchronizedBeforeSuiteNode1FuncWithReturnValue once!")
	}
	data.synchronizedBeforeSuiteNode1FuncWithReturnValue = f
	return true
}

func (data *SynchronizedSuiteCallbacksData) AppendSynchronizedAfterSuiteNode1Func(f func(context.Context)) bool {
	data.synchronizedAfterSuiteNode1Funcs = append(data.synchronizedAfterSuiteNode1Funcs, f)
	return true
}
