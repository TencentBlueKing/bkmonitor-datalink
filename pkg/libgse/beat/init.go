// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package beat

import (
	"crypto/md5"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/elastic/beats/libbeat/cfgfile"
	"github.com/elastic/beats/libbeat/cmd/instance"
	"github.com/elastic/beats/libbeat/common"
	libbeatlogp "github.com/elastic/beats/libbeat/logp"

	bkcommon "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/gse"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/logp"
	outputgse "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/output/gse"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/pidfile"
	reloader2 "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/reloader"
	bkstorage "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/storage"
)

type pathConfig struct {
	PidFilePath string `config:"pid"`
	DataPath    string `config:"data"`
}

const (
	pathConfigField    = "path"
	resourceLimitField = "resource_limit"
)

var defaultPathConfig = pathConfig{
	PidFilePath: "",
	DataPath:    "./data",
}

var (
	reloader     *reloader2.Reloader
	mutex        sync.Mutex
	rawconfig    *Config
	beatSettings instance.Settings

	// resourceMutex protects the ownership flags below. freeResource may be
	// called both by the framework shutdown path and by Stop, so releasing the
	// same PID lock or storage twice must be excluded rather than tolerated.
	resourceMutex sync.Mutex
	pidLocked     bool
	storageInited bool

	// closeStorage and unlockPIDFunc are test seams; production always closes
	// Storage synchronously before releasing the PID file lock (Stage 4).
	closeStorage  = bkstorage.CloseWithError
	unlockPIDFunc = pidfile.UnLock
)

// ErrNotRunning is returned by Stop when the beat was not running. Stop still
// attempts cleanup in that case, so callers may use it as an idempotent process
// cleanup entry.
var ErrNotRunning = errors.New("no beat running")

func baseInit(beatName string, version string) (*Config, error) {
	rawconfig = nil
	ReloadChan = make(chan bool)
	Done = make(chan bool)
	StopRequested = make(chan struct{})
	commonBKBeat = BKBeat{
		Finished:    false,
		BeaterState: BeaterBeforeOpening,
		Done:        make(chan struct{}),
	}
	cfgfile.ChangeDefaultCfgfileFlag(beatName)

	flag.Parse()

	gse.GseCheck = *gseCheck
	gse.IsContainerMode = *isContainerMode

	// Print version
	versionFlag := flag.Lookup("v")
	if versionFlag.Value.String() == "true" {
		fmt.Printf("%s\n", version)
		os.Exit(0)
	}

	// Get Pid file path
	var err error
	rawconfig, err = cfgfile.Load("", nil)
	if err != nil {
		commonBKBeat.BeaterState = BeaterFailToOpen
		return nil, err
	}
	var pathCfg *common.Config
	pathConfig := pathConfig(defaultPathConfig)
	if rawconfig.HasField(pathConfigField) {
		pathCfg, err = rawconfig.Child(pathConfigField, -1)
		if err != nil {
			commonBKBeat.BeaterState = BeaterFailToOpen
			return nil, err
		}
		err = pathCfg.Unpack(&pathConfig)
		if err != nil {
			commonBKBeat.BeaterState = BeaterFailToOpen
			return nil, err
		}
	} else {
		pathConfig.PidFilePath = ""
	}
	pidFilePath, err := bkcommon.MakePifFilePath(beatName, pathConfig.PidFilePath)
	if err != nil {
		commonBKBeat.BeaterState = BeaterFailToOpen
		return nil, err
	}

	// Reload event
	if *reloadFlag {
		err = reloader2.ReloadEvent(beatName, pidFilePath)
		if err != nil {
			fmt.Println(err.Error())
		}
		os.Exit(0)
	}

	if *testMode {
		// -T 只做启动/采样诊断：使用进程内空存储，既不锁正式 PID，
		// 也不读取、创建或迁移正式进度库。
		bkstorage.InitMemory()
		markStorageInited()
	} else {
		// 非 gsecheck 时需要锁定 pid
		if !*gseCheck {
			err = pidfile.TryLock(pidFilePath)
			if err != nil {
				commonBKBeat.BeaterState = BeaterFailToOpen
				return nil, err
			}
			markPIDLocked()
		}

		// Init bkstorage
		dbName := ".bkpipe.db"
		// gsecheck 时使用 init db
		if *gseCheck {
			dbName = ".bkpipe.init.db"
		}
		dbFilePath := filepath.Join(pathConfig.DataPath, beatName+dbName)
		err = bkstorage.Init(dbFilePath, nil)
		if err != nil {
			commonBKBeat.BeaterState = BeaterFailToOpen
			freeResource()
			return nil, fmt.Errorf("initializing storage %s error: %v", dbFilePath, err)
		}
		markStorageInited()
	}

	outputgse.ResetStartupCancel()
	startupSigCh := make(chan os.Signal, 2)
	signal.Notify(startupSigCh, os.Interrupt, syscall.SIGTERM)
	var startupSigOnce sync.Once
	stopStartupSig := func() {
		startupSigOnce.Do(func() {
			signal.Stop(startupSigCh)
			close(startupSigCh)
		})
	}
	go func() {
		for sig := range startupSigCh {
			if logp.L != nil {
				logp.L.Warnf("received signal %v during startup, cancelling gse output startup", sig)
			}
			outputgse.CancelStartup()
		}
	}()

	errorMessageChan = make(chan error)
	wg.Add(1)
	// Init libbeat
	go func() {
		beatSettings.Name = beatName
		beatSettings.Version = version
		err := instance.Run(beatSettings, creator)
		if err != nil {
			commonBKBeat.BeaterState = BeaterFailToOpen
			freeResource()
			wg.Done()
			errorMessageChan <- err
			return
		}
		close(Done)
		return
	}()
	wg.Wait()
	stopStartupSig()

	err, ok := <-errorMessageChan
	if ok {
		err = fmt.Errorf("failed to initialize libbeat: %s", err.Error())
		fmt.Println(err.Error())
		return nil, err
	}

	logp.SetLogger(libbeatlogp.L())

	if !*testMode {
		// Init reloader
		reloader = reloader2.NewReloader(beatName, &commonBKBeat)
		if err := reloader.Run(pidFilePath); err != nil {
			logp.L.Errorf(err.Error())
			commonBKBeat.BeaterState = BeaterFailToOpen
			stopReloader()
			freeResource()
			return nil, err
		}
	}

	commonBKBeat.BeaterState = BeaterRunning

	if rcf, enabled := getResourceLimit(); enabled {
		SetResourceLimit(getResourceIdentify(beatName), rcf.Cpu, rcf.Mem)
	}

	return commonBKBeat.LocalConfig, nil
}

type resourceConfig struct {
	Enabled bool    `config:"enabled"`
	Cpu     float64 `config:"cpu"`
	Mem     int     `config:"mem"`
}

func getResourceLimit() (*resourceConfig, bool) {
	resourceCfg, err := rawconfig.Child(resourceLimitField, -1)
	if err != nil {
		return nil, false
	}

	var rcf resourceConfig
	if err := resourceCfg.Unpack(&rcf); err != nil {
		return nil, false
	}

	// 禁用 cgroups
	if !rcf.Enabled {
		return nil, false
	}

	return &rcf, true
}

func getResourceIdentify(name string) string {
	dir, err := filepath.Abs(filepath.Dir(os.Args[0]))
	if err != nil {
		return name
	}

	return fmt.Sprintf("%s-%x", name, md5.Sum([]byte(dir)))
}

// Init initializes user's beat
func Init(beatName string, version string) (*Config, error) {
	mutex.Lock()
	if !beatNotRunning() {
		mutex.Unlock()
		return nil, fmt.Errorf("%s has already been created", beatName)
	}
	config, err := baseInit(beatName, version)
	mutex.Unlock()
	return config, err
}

// InitWithPublishConfig initializes user's beat with user specified publish config
func InitWithPublishConfig(beatName string, version string, pubConfig PublishConfig, settings instance.Settings) (*Config, error) {
	mutex.Lock()
	if !beatNotRunning() {
		mutex.Unlock()
		return nil, fmt.Errorf("%s has already been created", beatName)
	}
	publishConfig = pubConfig
	beatSettings = settings
	config, err := baseInit(beatName, version)

	mutex.Unlock()
	return config, err
}

func markPIDLocked() {
	resourceMutex.Lock()
	pidLocked = true
	resourceMutex.Unlock()
}

func markStorageInited() {
	resourceMutex.Lock()
	storageInited = true
	resourceMutex.Unlock()
}

// freeResource releases the PID lock and the storage acquired by this process.
// It is idempotent, so the framework shutdown path, Stop and error paths may all
// call it without closing the same resource twice.
func freeResource() {
	resourceMutex.Lock()
	unlockPID := pidLocked
	shouldCloseStorage := storageInited
	pidLocked = false
	storageInited = false
	resourceMutex.Unlock()

	if shouldCloseStorage && closeStorage != nil {
		if err := closeStorage(); err != nil {
			if logp.L != nil {
				logp.L.Errorf("stage 4 close storage failed: %v", err)
			} else {
				fmt.Fprintf(os.Stderr, "stage 4 close storage failed: %v\n", err)
			}
		}
	}
	if unlockPID && unlockPIDFunc != nil {
		unlockPIDFunc()
	}
}

// stopReloader stops and clears the reloader. -T does not create a reloader, so
// Stop must not assume it exists.
func stopReloader() {
	resourceMutex.Lock()
	r := reloader
	reloader = nil
	resourceMutex.Unlock()

	if r != nil {
		r.Stop()
	}
}

// GetConfig fetch the config instance of user's beat
func GetConfig() *Config {
	if beatNotRunning() {
		return nil
	}
	return commonBKBeat.LocalConfig
}

func GetRawConfig() *Config {
	return rawconfig
}

// Send sends a mapstr event
func Send(event MapStr) bool {
	return publishEvent(bkEventToEvent(event))
}

// SendEvent sends a Event type event
func SendEvent(event Event) bool {
	return publishEvent(formatEvent(event))
}

// publishEvent is shared by Send and SendEvent. In managed preview mode it only
// publishes: the coordinator owns termination and output draining. The legacy
// -T diagnostic keeps the original sleep-and-exit behavior.
func publishEvent(event Event) bool {
	if beatNotRunning() {
		return false
	}
	client := commonBKBeat.getClient()
	if client == nil {
		return false
	}
	(*client).Publish(event)
	if *testMode && !managedPreview.isEnabled() {
		time.Sleep(time.Second * 2)
		os.Exit(0)
	}
	return true
}

// Stop stops the beat and releases resources acquired by this process.
//
// Cleanup runs even when the beat never reached the running state, so Stop can
// be used as an idempotent process cleanup entry. In that case it returns
// ErrNotRunning, but resources acquired during a partial initialization are
// still released.
func Stop() error {
	mutex.Lock()
	running := !beatNotRunning()

	// Cleanup is safe and meaningful even when the beat never reached the
	// running state (partial initialization), so it runs unconditionally.
	// commonBKBeat.Stop itself only releases the publisher client when the
	// beat is actually running, and freeResource only releases resources that
	// this process acquired. The publisher client is closed before storage in
	// every mode; managed preview defers both until Registrar.Stop returned.
	outputgse.CancelStartup()
	commonBKBeat.stopPublish()
	commonBKBeat.Stop()
	stopReloader()
	freeResource()
	if running {
		logp.SetLogger(nil)
		commonBKBeat.BeaterState = BeaterStoped
	}
	mutex.Unlock()

	if !running {
		return ErrNotRunning
	}
	return nil
}
