package assets

import (
	"sync"

	"github.com/tianwei/diskless/internal/storage"
)

// clientLifecycle 按 MAC 串行化“启动准备（建 LUN/克隆）”与“清理（身份层、超管盘、克隆）”。
// 两者都在本进程内执行；跨实例的存储写入没有共享锁，但至少保证本机的启动与清理不会交错。
var clientLifecycle sync.Map // normalized MAC -> *sync.Mutex

// LockClientLifecycle 取得一台客户机的生命周期锁，返回解锁函数。
// 锁内只做存储操作，不要再查数据库：调用方可能已经持有数据库写事务。
func LockClientLifecycle(mac string) func() {
	key := storage.NormalizeMAC(mac)
	lock, _ := clientLifecycle.LoadOrStore(key, &sync.Mutex{})
	mutex := lock.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}
