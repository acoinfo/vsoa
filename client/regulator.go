package client

import (
	"strings"
	"time"

	"github.com/acoinfo/vsoa/protocol"
)

type clientSlot struct {
	raw     *protocol.Message
	conn    *connection
	sub     *subscription
	handler func(*protocol.Message)
}

func (c *Client) NoopPublish(_ *protocol.Message) {}

func (c *Client) Slot(url string, onPublish func(*protocol.Message)) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.deleted {
		return ErrShutdown
	}
	if c.slotList == nil {
		c.slotList = make(map[string]*clientSlot)
	}
	if onPublish == nil {
		onPublish = c.NoopPublish
	}
	c.slotList[url] = &clientSlot{handler: onPublish}
	return nil
}

func (c *Client) UnSlot(url string) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.current == nil {
		return ErrUnAuthed
	}
	c.removeSlotLocked(url)
	return nil
}

func (c *Client) removeSlotLocked(url string) {
	if _, ok := c.slotList[url]; !ok {
		if route, ok := strings.CutSuffix(url, "/"); ok {
			url = route
		}
	}
	delete(c.slotList, url)
}

func (c *Client) StartRegulator(interval time.Duration) error {
	if interval < time.Millisecond {
		return ErrRegulatorTooFast
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.deleted {
		return ErrShutdown
	}
	if c.regulator != nil {
		return ErrStartRegulator
	}
	stop := make(chan struct{})
	c.regulator = stop
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				c.sampleSlots(stop)
			case <-stop:
				return
			}
		}
	}()
	return nil
}

func (c *Client) StopRegulator() error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.regulator == nil {
		return ErrStopRegulator
	}
	close(c.regulator)
	c.regulator = nil
	for _, slot := range c.slotList {
		slot.raw, slot.conn, slot.sub = nil, nil, nil
	}
	return nil
}

func (c *Client) sampleSlots(stop <-chan struct{}) {
	c.mutex.Lock()
	slots := make(map[string]*clientSlot, len(c.slotList))
	for url, slot := range c.slotList {
		if slot.raw != nil {
			slots[url] = slot
		}
	}
	c.mutex.Unlock()
	for url, slot := range slots {
		c.mutex.Lock()
		if c.regulator != stop {
			c.mutex.Unlock()
			return
		}
		msg := slot.raw
		valid := msg != nil && c.slotList[url] == slot && c.current == slot.conn &&
			slot.conn.subscription(url) == slot.sub
		slot.raw, slot.conn, slot.sub = nil, nil, nil
		c.mutex.Unlock()
		if valid {
			slot.handler(msg)
		}
	}
}
