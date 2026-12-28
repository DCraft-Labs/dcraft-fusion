package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// /proc/self/environ shows what the process was started with, whatever it deletes later. So the sink starts itself
// once more without the secrets and gets them through a pipe. This is the last wall: the engine that runs customers'
// steps cannot open files at all (sandbox.go). transform-worker/clean_environment.py does the same.
const secretsPipe = "FUSION_SECRETS_FD"

var secretName = regexp.MustCompile(`(?i)SECRET|PASSW|TOKEN|KEY|CREDENTIAL|REDIS_URL|DATABASE_URL|DSN`)

// hideSecrets must run first, before other threads and connections exist. It returns in the second start only.
func hideSecrets() error {
	if fd, ok := os.LookupEnv(secretsPipe); ok {
		os.Unsetenv(secretsPipe)
		n, err := strconv.Atoi(fd)
		if err != nil {
			return errors.New(secretsPipe + " is not a number")
		}
		pipe := os.NewFile(uintptr(n), "secrets")
		defer pipe.Close()
		secrets := map[string]string{}
		data, err := io.ReadAll(pipe)
		if err == nil {
			err = json.Unmarshal(data, &secrets)
		}
		if err != nil {
			return errors.New("the secrets of the first start could not be read") // the error could hold a part of them
		}
		for name, value := range secrets {
			if err := os.Setenv(name, value); err != nil {
				return fmt.Errorf("set %s: %w", name, err)
			}
		}
		return nil
	}
	left, secrets := splitEnvironment(os.Environ())
	if len(secrets) == 0 {
		return nil
	}
	data, err := json.Marshal(secrets)
	if err != nil {
		return err
	}
	if len(data) > 60000 { // more than a pipe holds
		return errors.New("the secrets in the environment of the sink are longer than 60000 characters in all: remove those that it does not need")
	}
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil { // stays open in the second start, unlike os.Pipe
		return err
	}
	if _, err := syscall.Write(fds[1], data); err != nil {
		return err
	}
	syscall.Close(fds[1])
	self, err := os.Executable()
	if err != nil {
		return err
	}
	return fmt.Errorf("start again without the secrets: %w", syscall.Exec(self, os.Args, append(left, secretsPipe+"="+strconv.Itoa(fds[0]))))
}

func splitEnvironment(all []string) (left []string, secrets map[string]string) {
	secrets = map[string]string{}
	for _, entry := range all {
		name, value, _ := strings.Cut(entry, "=")
		if secretName.MatchString(name) {
			secrets[name] = value
		} else {
			left = append(left, entry)
		}
	}
	return left, secrets
}
