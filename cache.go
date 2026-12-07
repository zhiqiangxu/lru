package lru

import (
	"container/list"
	"fmt"
	"sync"
	"time"

	"github.com/zhiqiangxu/util"
	"github.com/zhiqiangxu/util/skl"
)

type cache struct {
	rwLock           sync.RWMutex
	wg               sync.WaitGroup
	maxEntries       int
	gcIntervalSecond int
	closeCh          chan struct{}
	onEvicted        func(key Key, value interface{})
	ll               *list.List //最新用到的key在头部，最久未用到的key在尾部
	cache            map[interface{}]*list.Element
	toExpire         skl.SkipList //维护过期时间到key的映射
	noLock           bool
	clock            Clock
}

// Option is a functional option for configuring the cache
type Option func(*cache)

// Clock supplies the current time used for entry expiration.
// NewCache uses the system clock unless WithClock is provided.
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// WithClock sets the time source used for expiration checks.
func WithClock(clock Clock) Option {
	return func(c *cache) {
		c.clock = clock
	}
}

// WithNoLock disables internal locking so that locks can be managed externally
func WithNoLock() Option {
	return func(c *cache) {
		c.noLock = true
	}
}

// WithGCInterval sets the garbage collection interval in seconds
// If not set or set to 0, no background GC goroutine will run
func WithGCInterval(seconds int) Option {
	return func(c *cache) {
		c.gcIntervalSecond = seconds
	}
}

// WithOnEvicted sets the callback function called when an entry is evicted
// Note: lock is held when onEvicted is called
func WithOnEvicted(fn func(key Key, value interface{})) Option {
	return func(c *cache) {
		c.onEvicted = fn
	}
}

func (c *cache) lock() {
	if !c.noLock {
		c.rwLock.Lock()
	}
}

func (c *cache) unlock() {
	if !c.noLock {
		c.rwLock.Unlock()
	}
}

func (c *cache) rlock() {
	if !c.noLock {
		c.rwLock.RLock()
	}
}

func (c *cache) runlock() {
	if !c.noLock {
		c.rwLock.RUnlock()
	}
}

type entry struct {
	key       Key
	value     interface{}
	timeoutTS int64
}

type txn cache

func (t *txn) Add(key Key, value interface{}, expireSeconds int) (new bool) {
	new = (*cache)(t).addLocked(key, value, expireSeconds)
	return
}

func (t *txn) Get(key Key) (value interface{}, ok bool) {
	value, ok = (*cache)(t).getLocked(key)
	return
}

func (t *txn) Remove(key Key) {
	(*cache)(t).removeLocked(key)
}

func (t *txn) Len() int {
	return (*cache)(t).lenLocked()
}

// NewCache creates a new Cache
func NewCache(maxEntries int, opts ...Option) Cache {
	c := &cache{
		maxEntries: maxEntries,
		closeCh:    make(chan struct{}),
		ll:         list.New(),
		cache:      make(map[interface{}]*list.Element),
		toExpire:   skl.NewSkipList(),
		clock:      systemClock{},
	}

	for _, opt := range opts {
		opt(c)
	}
	if c.clock == nil {
		panic("clock cannot be nil")
	}

	if c.noLock && c.gcIntervalSecond > 0 {
		panic("noLock and gcIntervalSecond cannot be both enabled")
	}

	if c.gcIntervalSecond > 0 {
		util.GoFunc(&c.wg, c.gc)
	}
	return c
}

// GCLocked performs one round of garbage collection to remove expired entries.
// Caller must hold the lock.
func (c *cache) GCLocked() {
	c.gcLocked()
}

func (c *cache) nowSeconds() int64 {
	return c.clock.Now().Unix()
}

func (c *cache) gcLocked() {
	nowSecond := c.nowSeconds()
	for {
		timeoutTS, expireValues, ok := c.toExpire.Head()
		if !ok || timeoutTS > nowSecond {
			break
		}
		for key := range expireValues.(map[interface{}]struct{}) {
			if ele, hit := c.cache[key]; hit {
				c.removeElement(ele)
			} else {
				panic("bug in cache3")
			}
		}
	}
}

func (c *cache) gc() {
	ticker := time.NewTicker(time.Duration(c.gcIntervalSecond) * time.Second)
	for {
		select {
		case <-ticker.C:
			c.lock()
			c.gcLocked()
			c.unlock()
		case <-c.closeCh:
			return
		}
	}
}

func (c *cache) Add(key Key, value interface{}, expireSeconds int) (new bool) {

	c.lock()
	defer c.unlock()

	return c.addLocked(key, value, expireSeconds)

}

//lint:ignore U1000 Ignore unused function temporarily for debugging
func (c *cache) debug() {
	i := 0
	for e := c.ll.Front(); e != nil; e = e.Next() {
		i++
	}
	if i != c.ll.Len() {
		panic(fmt.Sprintf("bug, i:%d vs l:%d", i, c.ll.Len()))
	}
	if c.ll.Len() != len(c.cache) {
		panic("bug")
	}
}

func (c *cache) addLocked(key Key, value interface{}, expireSeconds int) (new bool) {
	// expireSeconds < 0
	if expireSeconds < 0 {
		panic("expireSeconds < 0")
	}

	nowSeconds := c.nowSeconds()
	var oldTimeoutTS, timeoutTS int64
	if expireSeconds > 0 {
		timeoutTS = int64(expireSeconds) + nowSeconds
	}

	if ee, ok := c.cache[key]; ok {
		c.ll.MoveToFront(ee)
		ee.Value.(*entry).value = value
		oldTimeoutTS = ee.Value.(*entry).timeoutTS
		if oldTimeoutTS > 0 && oldTimeoutTS < nowSeconds {
			new = true
		}
		ee.Value.(*entry).timeoutTS = timeoutTS
	} else {
		new = true
		ele := c.ll.PushFront(&entry{key, value, timeoutTS})
		c.cache[key] = ele
		if c.maxEntries != 0 && c.ll.Len() > c.maxEntries {
			c.remove1ExpiredOrOldest()
		}
	}

	if oldTimeoutTS == timeoutTS {
		return
	}

	if oldTimeoutTS != 0 {
		c.removeKeyFromExpire(key, oldTimeoutTS)
	}

	if timeoutTS == 0 {
		return
	}

	c.addKeyToExpire(key, timeoutTS)

	return
}

func (c *cache) Txn(funcLocked func(t Txn)) {
	c.lock()
	defer c.unlock()

	funcLocked((*txn)(c))
}

func (c *cache) CompareAndSet(key Key, funcLocked func(value interface{}, exists bool, t Txn)) {
	c.lock()
	defer c.unlock()

	value, ok := c.getLocked(key)
	funcLocked(value, ok, (*txn)(c))
}

func (c *cache) Get(key Key) (value interface{}, ok bool) {
	c.lock()
	defer c.unlock()

	return c.getLocked(key)
}

func (c *cache) RGet(key Key) (value interface{}, ok bool) {
	c.rlock()
	defer c.runlock()

	if ele, hit := c.cache[key]; hit {
		timeoutTS := ele.Value.(*entry).timeoutTS
		if timeoutTS == 0 {
			return ele.Value.(*entry).value, true
		}
		if timeoutTS >= c.nowSeconds() {
			return ele.Value.(*entry).value, true
		}
	}
	return nil, false
}

func (c *cache) getLocked(key Key) (value interface{}, ok bool) {
	if ele, hit := c.cache[key]; hit {
		timeoutTS := ele.Value.(*entry).timeoutTS
		if timeoutTS == 0 {
			c.ll.MoveToFront(ele)
			return ele.Value.(*entry).value, true
		}
		if timeoutTS >= c.nowSeconds() {
			c.ll.MoveToFront(ele)
			return ele.Value.(*entry).value, true
		}
	}
	return nil, false
}

func (c *cache) Len() int {
	c.rlock()
	defer c.runlock()

	return c.ll.Len()
}

func (c *cache) lenLocked() int {
	return c.ll.Len()
}

func (c *cache) Remove(key Key) {
	c.lock()
	defer c.unlock()

	c.removeLocked(key)
}

func (c *cache) Range(funcLocked func(key Key, value interface{}, expireTime int64) bool) {
	now := c.nowSeconds()

	c.lock()
	defer c.unlock()

	ele := c.ll.Front()
	for {
		if ele == nil {
			break
		}
		ent := ele.Value.(*entry)
		timeoutTS := ent.timeoutTS
		if timeoutTS == 0 || timeoutTS > now {
			if !funcLocked(ent.key, ent.value, ent.timeoutTS) {
				return
			}
		}
		ele = ele.Next()
	}
}

func (c *cache) Reverse(funcLocked func(key Key, value interface{}, expireTime int64) bool) {
	now := c.nowSeconds()

	c.lock()
	defer c.unlock()

	ele := c.ll.Back()
	for {
		if ele == nil {
			break
		}
		ent := ele.Value.(*entry)
		timeoutTS := ent.timeoutTS
		if timeoutTS == 0 || timeoutTS > now {
			if !funcLocked(ent.key, ent.value, ent.timeoutTS) {
				return
			}
		}
		ele = ele.Prev()
	}
}

func (c *cache) removeLocked(key Key) {
	if ele, hit := c.cache[key]; hit {
		c.removeElement(ele)
	}
}
func (c *cache) remove1ExpiredOrOldest() {
	timeoutTS, expireValues, ok := c.toExpire.Head()
	if !ok || timeoutTS > c.nowSeconds() {
		// 没有过期的key，按LRU来淘汰
		ele := c.ll.Back()
		if ele != nil {
			c.removeElement(ele)
		}
		return
	}
	// 有过期的key，按过期来淘汰
	for key := range expireValues.(map[interface{}]struct{}) {
		if ele, hit := c.cache[key]; hit {
			c.removeElement(ele)
			return
		}
		panic("bug in cache2")
	}
}

func (c *cache) removeElement(e *list.Element) {
	c.ll.Remove(e)
	entry := e.Value.(*entry)
	delete(c.cache, entry.key)
	if entry.timeoutTS != 0 {
		c.removeKeyFromExpire(entry.key, entry.timeoutTS)
	}
	if c.onEvicted != nil {
		c.onEvicted(entry.key, entry.value)
	}
}

func (c *cache) removeKeyFromExpire(key Key, timeoutTS int64) {
	value, ok := c.toExpire.Get(timeoutTS)
	if !ok {
		panic("bug in cache")
	}
	oldExpireValues := value.(map[interface{}]struct{})
	delete(oldExpireValues, key)
	if len(oldExpireValues) == 0 {
		c.toExpire.Remove(timeoutTS)
	}
}

func (c *cache) addKeyToExpire(key Key, timeoutTS int64) {
	var expireValues map[interface{}]struct{}
	value, ok := c.toExpire.Get(timeoutTS)
	if ok {
		expireValues = value.(map[interface{}]struct{})
	} else {
		expireValues = make(map[interface{}]struct{})
	}

	expireValues[key] = struct{}{}

	if !ok {
		c.toExpire.Add(timeoutTS, expireValues)
	}
}

func (c *cache) Close() {
	// the only thing it does now is to recycle gc goroutine if any
	close(c.closeCh)
	c.wg.Wait()
}
