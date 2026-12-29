package main

// The numbers BOB's build schema gives its commands (op) and their params
// (num): a task names its command and args by them (docs:
// contracts/minion-build/, Commands), so the minion carries no command
// names. cmd/bob-factory/build.go declares the same numbers, and a test
// there checks it against this file.
const (
	opSleep          = 1
	opExit           = 2
	opHello          = 3
	opLs             = 4
	opDownload       = 5
	opStreamDownload = 6
	opUpload         = 7
	opStreamUpload   = 8
	opRm             = 9
	opWalk           = 10
	opShell          = 11
	// opSwitchConnection is 22: 12 was its op as switch, which builds made
	// before the rename keep (a legacy command), never used again.
	opSwitchConnection = 22
	opVolumes          = 13
	opFeedback         = 14
	// opTunnel: core opens streams through the minion's host (its front,
	// SOCKS, HTTP or a forward, is core's alone). 16 was a port forward's
	// before the fronts were core's: never used again.
	opTunnel = 15
	// opReverseTunnel listens on the minion's host: its streams are the
	// minion's.
	opReverseTunnel = 17
	// opDelegate makes the minion a delegate (delegate.go): it dials the
	// minions of targets that name its session, for core.
	opDelegate = 18
	// opReverseDelegate makes it a delegate the other way: it listens, and
	// carries the minions that dial it (delegate_reverse.go).
	opReverseDelegate = 19
	// opScreenshot takes a picture of the host's screen (screenshot.go).
	opScreenshot = 20
	// opEditConnection puts a connection core sends at a place in the minion's
	// (edit.go).
	opEditConnection = 21
	// opAddConnection puts a connection core sends after the minion's
	// (edit.go).
	opAddConnection = 23
	// opRemoveConnection takes one of the minion's connections out
	// (edit.go).
	opRemoveConnection = 24
	// opPs lists the host's processes, and opKill ends one of them (ps.go).
	opPs   = 25
	opKill = 26
	// opEnv, opIfaces and opNetstat answer with a table (table.go): the
	// minion's environment, the host's network interfaces, its sockets.
	opEnv     = 27
	opIfaces  = 28
	opNetstat = 29
	// opRoutes, opArp, opLogons and opSoftware answer with a table too: the
	// host's routes, its neighbours, who is logged on, what is installed.
	opRoutes   = 30
	opArp      = 31
	opLogons   = 32
	opSoftware = 33
	// opBattery watches the host's battery, sending events as its level
	// steps and its power source changes (battery.go).
	opBattery = 34
	// opMicrophone streams what the host's microphone hears (microphone.go).
	opMicrophone = 35
	// opAudioInputs lists the inputs opMicrophone may record, a table
	// (audio_inputs.go).
	opAudioInputs = 36
	// opWebcam streams what the host's camera sees (webcam.go).
	opWebcam = 37
	// opVideoInputs lists the cameras opWebcam may stream, a table
	// (video_inputs.go).
	opVideoInputs = 38
	// opScreenStream streams the host's screen (screen_stream.go).
	opScreenStream = 39
	// opRunScript runs a preprocessed script fed on stdin (tasks.go).
	opRunScript = 40
	// Windows registry browser commands (reg.go, reg_windows.go).
	opRegUsers       = 41
	opRegLs          = 42
	opRegWalk        = 43
	opRegSearch      = 44
	opRegCreateKey   = 45
	opRegDeleteKey   = 46
	opRegSetValue    = 47
	opRegDeleteValue = 48
	// opMassDownload walks a directory and downloads matching files (mass_download.go).
	opMassDownload = 49
)

// Params, by command.
const (
	sleepInterval = 1
	sleepJitter   = 2

	lsPath       = 1
	lsCredential = 2

	downloadPath       = 1
	downloadMaxRate    = 2
	downloadCredential = 3

	streamDownloadPath       = 1
	streamDownloadMaxRate    = 2
	streamDownloadCredential = 3

	uploadArgFile       = 1
	uploadArgPath       = 2
	uploadArgOverwrite  = 3
	uploadArgMaxRate    = 4
	uploadArgCredential = 5

	streamUploadStream     = 1
	streamUploadPath       = 2
	streamUploadOverwrite  = 3
	streamUploadMaxRate    = 4
	streamUploadCredential = 5

	rmPath       = 1
	rmRecursive  = 2
	rmCredential = 3

	walkPath       = 1
	walkDepth      = 2
	walkMaxFolders = 3
	walkHidden     = 4
	walkOneFS      = 5
	walkCredential = 6

	shellCommand = 1
	shellTimeout = 2

	switchConnectionConn = 1
	switchConnectionFor  = 2

	// editConnectionConnection is the connection, whole, in core's numbered form.
	editConnectionConn       = 1
	editConnectionConnection = 2

	// addConnectionConnection is the connection, whole; addConnectionSwitch
	// moves there once it is added.
	addConnectionConnection = 1
	addConnectionSwitch     = 2

	// removeConnectionConn is the place of the connection to take out.
	removeConnectionConn = 1

	feedbackLevel   = 1
	feedbackMessage = 2

	// A tunnel's front, port and destination are core's: each stream's
	// tunnel item names where it goes.
	tunnelTimeout    = 2
	tunnelMaxStreams = 3

	// A reverse tunnel's bind and listen are the minion's: where it
	// listens. Its front and destination are core's alone: those params
	// carry no num, and never come.
	reverseTunnelBind       = 1
	reverseTunnelListen     = 2
	reverseTunnelTimeout    = 3
	reverseTunnelMaxStreams = 4
	// reverseTunnelUDP: listen for datagrams, a stream for each address
	// they come from.
	reverseTunnelUDP = 5
)

// A screenshot's params: which screen (0 every one), PNG or JPEG and the
// JPEG's quality, and on Linux the X display.
const (
	screenshotScreen   = 1
	screenshotFormat   = 2
	screenshotQuality  = 3
	screenshotXDisplay = 4
)

// A kill's params: the process; when it started, unix seconds, as a
// process list said it (0: whatever has the pid); whether it ends at once.
const (
	killPid     = 1
	killStarted = 2
	killForce   = 3
)

// A battery monitor's params: the level's step (percent), how often it
// reads, and for how long (0: until cancelled).
const (
	batteryStep     = 1
	batteryInterval = 2
	batteryFor      = 3
)

// A microphone stream's params: the sample rate (Hz), channels (1 or 2),
// the input (a part of its name; none, the host's default), and for how
// long (0: until cancelled).
const (
	microphoneRate     = 1
	microphoneChannels = 2
	microphoneDevice   = 3
	microphoneFor      = 4

	// A webcam stream's params: its pictures' size ("640x480"), their rate
	// (a second), the camera (a part of its name), the quality of the JPEGs
	// made here, for how long.
	webcamSize    = 1
	webcamRate    = 2
	webcamDevice  = 3
	webcamQuality = 4
	webcamFor     = 5

	// A screen stream's params: the screen (0 every one), the rate (a
	// second), the scale (percent), the JPEGs' quality, the X display, for
	// how long.
	screenStreamScreen   = 1
	screenStreamRate     = 2
	screenStreamScale    = 3
	screenStreamQuality  = 4
	screenStreamXDisplay = 5
	screenStreamFor      = 6
)

// A reverse delegate's params.
const (
	reverseDelegateBind           = 1
	reverseDelegateListen         = 2
	reverseDelegateKind           = 3
	reverseDelegateMaxConnections = 4
)

// A run_script's wire params (emitted by factory.preprocess).
const (
	runScriptProgram = 1
	runScriptArgv    = 2
	runScriptStdin   = 3
	runScriptTimeout = 4
)

// Windows registry commands' params.
const (
	regLsPath = 1
	regLsUser = 2

	regWalkPath    = 1
	regWalkUser    = 2
	regWalkDepth   = 3
	regWalkMaxKeys = 4

	regSearchPath       = 1
	regSearchQuery      = 2
	regSearchUser       = 3
	regSearchDepth      = 4
	regSearchMaxMatches = 5

	regCreateKeyPath = 1
	regCreateKeyUser = 2

	regDeleteKeyPath      = 1
	regDeleteKeyRecursive = 2
	regDeleteKeyUser      = 3

	regSetValuePath  = 1
	regSetValueName  = 2
	regSetValueValue = 3
	regSetValueUser  = 4

	regDeleteValuePath = 1
	regDeleteValueName = 2
	regDeleteValueUser = 3

	massDownloadPath       = 1
	massDownloadExtensions = 2
	massDownloadMaxDays    = 3
	massDownloadMaxSize    = 4
	massDownloadMaxRate    = 5
	massDownloadCredential = 6
	massDownloadPaths      = 7
	massDownloadSkipHashes = 8
)
