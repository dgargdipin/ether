//go:build !windows

package service

func (s *Service) runManaged() error { return s.svc.Run() }
