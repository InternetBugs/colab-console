package cli

import (
	"bufio"
	"errors"
	"io"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type driveMount struct {
	prompt chan struct{}
	done   chan struct{}
	stdin  io.WriteCloser
	cancel func()
	url    string
	err    error
	failed sync.Once
}

func driveAuthURL(line string) bool {
	u, err := url.Parse(line)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Port() == "" &&
		(u.Host == "google.com" || strings.HasSuffix(u.Host, ".google.com"))
}

// Keep the original CLI and its credentials-propagation request alive while
// the user grants Drive access. The CLI waits for Enter, not an OAuth code.
func (c *Client) MountDrive(key, session string, opts RunColabOptions) (string, error) {
	c.driveMu.Lock()
	m := c.mounts[key]
	if m == nil {
		bin := c.host.ResolveColabBin()
		args := colabArgs([]string{"drivemount", "-s", session, "/content/drive"}, opts)
		cmd, stdin, stdout, stderr, err := c.host.SpawnInteractiveCLI(bin, args)
		if err != nil {
			c.driveMu.Unlock()
			return "", err
		}
		m = &driveMount{
			prompt: make(chan struct{}), done: make(chan struct{}),
			stdin: stdin, cancel: func() { c.host.KillChild(cmd) },
		}
		c.mounts[key] = m
		go c.waitMount(key, m, cmd, stdout, stderr)
	}
	c.driveMu.Unlock()
	select {
	case <-m.done:
		return "", m.err
	case <-m.prompt:
		return m.url, nil
	}
}

func (m *driveMount) fail(message string) {
	m.failed.Do(func() { m.err = errors.New(message) })
}

func (c *Client) waitMount(key string, m *driveMount, cmd *exec.Cmd, stdout, stderr io.Reader) {
	timer := time.AfterFunc(10*time.Minute, m.cancel)
	var wg sync.WaitGroup
	for _, stream := range []io.Reader{stdout, stderr} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.scanMount(m, stream)
		}()
	}
	wg.Wait()
	timer.Stop()
	if err := cmd.Wait(); err != nil {
		m.fail("Drive 挂载失败或授权已过期，请重新挂载")
	}
	c.host.Untrack(cmd)
	c.driveMu.Lock()
	delete(c.mounts, key)
	close(m.done)
	c.driveMu.Unlock()
}

func (c *Client) scanMount(m *driveMount, stream io.Reader) {
	scanner := bufio.NewScanner(stream)
	drivePrompt := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case oauthPromptRe.MatchString(line):
			m.fail("请先在账号页重新登录 Colab")
			m.cancel()
		case strings.Contains(line, "Google Drive Authorization needed"):
			drivePrompt = true
		case drivePrompt && driveAuthURL(line):
			c.driveMu.Lock()
			if m.url == "" {
				m.url = line
				close(m.prompt)
			}
			c.driveMu.Unlock()
		case strings.Contains(line, "credentials could not be propagated"):
			m.fail("Drive 授权失败，请用当前 Colab 账号重新授权")
		}
	}
	if scanner.Err() != nil {
		m.fail("读取 Drive 挂载结果失败")
		m.cancel()
	}
}

func (c *Client) PendingDrive(key string) (string, bool) {
	c.driveMu.Lock()
	defer c.driveMu.Unlock()
	m := c.mounts[key]
	if m == nil {
		return "", false
	}
	return m.url, true
}

func (c *Client) FinishDrive(key string, cancel bool) error {
	c.driveMu.Lock()
	m := c.mounts[key]
	if m == nil || m.url == "" || m.stdin == nil {
		c.driveMu.Unlock()
		return errors.New("Drive 授权已结束，请刷新挂载状态")
	}
	in := m.stdin
	m.stdin = nil
	c.driveMu.Unlock()
	if cancel {
		m.cancel()
	} else if _, err := io.WriteString(in, "\n"); err != nil {
		m.cancel()
		return errors.New("无法继续挂载，请重新授权")
	}
	_ = in.Close()
	<-m.done
	if cancel {
		return nil
	}
	return m.err
}

func (c *Client) TransferFile(session, local, remote string, upload bool, opts RunColabOptions) error {
	args := []string{"download", "-s", session, remote, local}
	if upload {
		args = []string{"upload", "-s", session, local, remote}
	}
	opts.Timeout = 5 * time.Minute
	if _, err := c.runColab(args, opts); err != nil {
		// The CLI may include its runtime token in file transfer errors.
		return errors.New("Colab CLI 文件传输失败，请确认会话和 Drive 挂载状态")
	}
	return nil
}

func (c *Client) RemoveTempFile(session, remote string, opts RunColabOptions) {
	opts.Timeout = 20 * time.Second
	_, _ = c.runColab([]string{"rm", "-s", session, remote}, opts)
}
