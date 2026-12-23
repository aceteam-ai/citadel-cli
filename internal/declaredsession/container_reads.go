package declaredsession

import "context"

type containerReadDial func(context.Context, *SessionStore, ContainerVerifier) (managerPeer, error)

func nativeContainerReadDial(ctx context.Context, session *SessionStore, verify ContainerVerifier) (managerPeer, error) {
	return DialContainerHolder(ctx, session, verify)
}

// ReadContainerStatus reads an existing container holder only. declaration is
// the current rendered declaration, not the source declaration's revision.
// verify must independently bind the socket peer to the current engine record.
// No engine launch, credential read, directory creation or saved input fallback
// is performed here. Optional old-holder evidence degrades to input unknown.
func ReadContainerStatus(ctx context.Context, session *SessionStore, declaration Declaration, version string, verify ContainerVerifier) (ManagedStatus, error) {
	return readContainerStatus(ctx, session, declaration, version, verify, nativeContainerReadDial)
}

func readContainerStatus(ctx context.Context, session *SessionStore, declaration Declaration, version string, verify ContainerVerifier, dial containerReadDial) (ManagedStatus, error) {
	return readContainer(ctx, session, declaration, version, verify, dial, func(peer managerPeer, status *ManagedStatus) error {
		projectInputStatus(ctx, status, declaration, peer)
		return nil
	})
}

// ReadContainerScreen requests sensitive text only after the container's peer,
// stored/live identity and current rendered declaration have been correlated.
func ReadContainerScreen(ctx context.Context, session *SessionStore, declaration Declaration, version string, verify ContainerVerifier) (ScreenSnapshot, error) {
	return readContainerScreen(ctx, session, declaration, version, verify, nativeContainerReadDial)
}

func readContainerScreen(ctx context.Context, session *SessionStore, declaration Declaration, version string, verify ContainerVerifier, dial containerReadDial) (ScreenSnapshot, error) {
	if !oneOf(declaration.Attach.Local, "interactive", "readonly") {
		return ScreenSnapshot{}, ErrRole
	}
	var value ScreenSnapshot
	read := false
	_, err := readContainer(ctx, session, declaration, version, verify, dial, func(peer managerPeer, status *ManagedStatus) error {
		if status.Classification != "running" {
			return ErrUnavailable
		}
		var err error
		value, err = readPeerScreen(ctx, peer, status.State)
		read = err == nil
		return err
	})
	if err != nil || !read {
		return ScreenSnapshot{}, ErrUnavailable
	}
	return value, nil
}

func readContainer(ctx context.Context, session *SessionStore, declaration Declaration, version string, verify ContainerVerifier, dial containerReadDial, read func(managerPeer, *ManagedStatus) error) (ManagedStatus, error) {
	status := ManagedStatus{Name: declaration.Name, Classification: "holder_lost", InputState: "unknown"}
	if session == nil || verify == nil || dial == nil || !declaration.IsContainer() || ValidateDeclaration(declaration) != nil || declaration.Name != session.Paths().Name || !validDigest(declaration.Revision) || version == "" || len(version) > 128 {
		return status, ErrManager
	}
	saved, present, err := session.ReadState()
	if err != nil || !present {
		return status, ErrManager
	}
	marker, stopped, err := session.ReadStopMarker()
	if err != nil {
		return status, ErrManager
	}
	peer, err := dial(ctx, session, verify)
	if err != nil {
		return status, ErrManager
	}
	defer peer.Close()
	live, err := peer.Status(ctx)
	if err != nil || session.validateState(live) != nil || !sameContainerReadRecord(saved, peer.Hello(), live) {
		return status, ErrManager
	}
	status.State, status.Classification, status.StopMarker = live, live.Phase, stopped
	switch {
	case stopped:
		status.Classification = "stopping"
		if marker.DeclarationRevision != declaration.Revision {
			status.Classification = "config_conflict"
		}
	case live.DeclarationRevision != declaration.Revision:
		status.Classification = "config_drift"
	case live.BinaryVersion != version:
		status.Classification = "holder_outdated"
	}
	if read != nil {
		if err := read(peer, &status); err != nil {
			return status, err
		}
	}
	return status, nil
}

func sameContainerReadRecord(saved State, hello Hello, live State) bool {
	return validIncarnation(saved.Incarnation) && saved.Name == hello.Name && saved.Name == live.Name &&
		saved.Incarnation == hello.Incarnation && saved.Incarnation == live.Incarnation &&
		saved.Holder == hello.Holder && saved.Holder == live.Holder && saved.Holder.PID == 1 && saved.Holder.UID != 0 &&
		saved.Scope == hello.Scope && saved.Scope == live.Scope && saved.Scope.Manager == "container" &&
		saved.Guarantee == ContainerGuarantee && live.Guarantee == ContainerGuarantee &&
		saved.ProtocolVersion == ProtocolVersion && hello.ProtocolVersion == ProtocolVersion && live.ProtocolVersion == ProtocolVersion &&
		saved.DeclarationRevision == hello.DeclarationRevision && saved.DeclarationRevision == live.DeclarationRevision &&
		saved.BinaryVersion == hello.BinaryVersion && saved.BinaryVersion == live.BinaryVersion
}
