package server

import (
	"errors"
	"golang.org/x/sys/windows/registry"
)

func checkRegistryPolicy() error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Policies\T3Tools\T3Code`, registry.READ|registry.WOW64_64KEY)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer k.Close()
	return errors.New("Windows registry managed policies are not supported")
}
