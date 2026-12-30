package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	cniversion "github.com/containernetworking/cni/pkg/version"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/k8snetworkplumbingwg/rdma-cni/pkg/cache"
	"github.com/k8snetworkplumbingwg/rdma-cni/pkg/rdma"
	rdmatypes "github.com/k8snetworkplumbingwg/rdma-cni/pkg/types"
	"github.com/k8snetworkplumbingwg/rdma-cni/pkg/utils"
)

//nolint:gochecknoinits
func init() {
	// this ensures that main runs only on main thread (thread group leader).
	// since namespace ops (unshare, setns) are done for a single thread, we
	// must ensure that the goroutine does not jump from OS thread to thread
	runtime.LockOSThread()
}

// Sets the initial log level configurations
// this is overridden by the "debug" CNI arg
var (
	logLevel = zerolog.InfoLevel
)

var (
	version = "master@git"
	commit  = "unknown commit"
	date    = "unknown date"
)

const (
	// prefix for RDMA device names in container namespace
	rdmaDevPrefix = "rdma_"
	// maxRdmaDevNameLen is the maximum RDMA device name length (IB_DEVICE_NAME_MAX - 1)
	maxRdmaDevNameLen = 63
)

type NsManager interface {
	GetNS(string) (ns.NetNS, error)
	GetCurrentNS() (ns.NetNS, error)
}

type nsManagerImpl struct {
}

func (nsm *nsManagerImpl) GetNS(nspath string) (ns.NetNS, error) {
	return ns.GetNS(nspath)
}

func (nsm *nsManagerImpl) GetCurrentNS() (ns.NetNS, error) {
	return ns.GetCurrentNS()
}

func newNsManager() NsManager {
	return &nsManagerImpl{}
}

type rdmaCniPlugin struct {
	rdmaManager rdma.Manager
	nsManager   NsManager
	stateCache  cache.StateCache
}

// Ensure RDMA subsystem mode is set to exclusive.
func (plugin *rdmaCniPlugin) ensureRdmaSystemMode() error {
	mode, err := plugin.rdmaManager.GetSystemRdmaMode()
	if err != nil {
		return fmt.Errorf("failed to get RDMA subsystem namespace awareness mode. %v", err)
	}
	log.Debug().Msgf("RDMA subsystem mode: %s", mode)
	if mode != rdma.RdmaSysModeExclusive {
		return fmt.Errorf("RDMA subsystem namespace awareness mode is set to %s, "+
			"expecting it to be set to %s, invalid system configurations", mode, rdma.RdmaSysModeExclusive)
	}
	return nil
}

func (plugin *rdmaCniPlugin) deriveDeviceIDFromResult(result *current.Result) (string, error) {
	log.Warn().Msgf("DeviceID attribute in network configuration is empty, " +
		"this may indicated that the delegate plugin is out of date.")

	var deviceID string
	var err error
	if len(result.Interfaces) == 1 {
		log.Debug().Msgf("Attempting to derive DeviceID from MAC.")
		deviceID, err = utils.GetVfPciDevFromMAC(result.Interfaces[0].Mac)
		if err != nil {
			return deviceID, fmt.Errorf("failed to derive PCI device ID from mac %q. %v", result.Interfaces[0].Mac, err)
		}
	} else {
		return deviceID, fmt.Errorf("\"DeviceID\" network configuration attribute is required for rdma CNI")
	}
	return deviceID, nil
}

// Parse network configurations
func (plugin *rdmaCniPlugin) parseConf(data []byte, envArgs string) (*rdmatypes.RdmaNetConf, error) {
	conf := rdmatypes.RdmaNetConf{}
	// Parse CNI args passed as env variables (not used ATM)
	if envArgs != "" {
		commonCniArgs := &conf.Args.CNI
		err := types.LoadArgs(envArgs, commonCniArgs)
		if err != nil {
			return nil, err
		}
		log.Debug().Msgf("ENV CNI_ARGS: %+v", commonCniArgs)
	}

	if err := json.Unmarshal(data, &conf); err != nil {
		return nil, fmt.Errorf("failed to load netconf: %+v", err)
	}
	log.Debug().Msgf("Network Configuration: %+v", conf)
	return &conf, nil
}

// Move RDMA device to namespace
func (plugin *rdmaCniPlugin) moveRdmaDevToNs(rdmaDev, nsPath string) error {
	log.Debug().Msgf("moving RDMA device %s to namespace %s", rdmaDev, nsPath)

	targetNs, err := plugin.nsManager.GetNS(nsPath)
	if err != nil {
		return fmt.Errorf("failed to open network namespace %s: %v", nsPath, err)
	}
	defer targetNs.Close()

	err = plugin.rdmaManager.MoveRdmaDevToNs(rdmaDev, targetNs)
	if err != nil {
		return fmt.Errorf("failed to move RDMA device %s to namespace. %v", rdmaDev, err)
	}
	return nil
}

// Move RDMA device from namespace to current (default) namespace
func (plugin *rdmaCniPlugin) moveRdmaDevFromNs(rdmaDev, nsPath string) error {
	log.Debug().Msgf("INFO: moving RDMA device %s from namespace %s to default namespace", rdmaDev, nsPath)

	sourceNs, err := plugin.nsManager.GetNS(nsPath)
	if err != nil {
		return fmt.Errorf("failed to open network namespace %s: %v", nsPath, err)
	}
	defer sourceNs.Close()

	targetNs, err := plugin.nsManager.GetCurrentNS()
	if err != nil {
		return fmt.Errorf("failed to open current network namespace: %v", err)
	}
	defer targetNs.Close()

	err = sourceNs.Do(func(_ ns.NetNS) error {
		// Move RDMA device to default namespace
		return plugin.rdmaManager.MoveRdmaDevToNs(rdmaDev, targetNs)
	})
	if err != nil {
		return fmt.Errorf("failed to move RDMA device %s to default namespace: %w", rdmaDev, err)
	}
	return err
}

func (plugin *rdmaCniPlugin) CmdAdd(args *skel.CmdArgs) error {
	log.Info().Msgf("RDMA-CNI: cmdAdd")
	var err error
	var conf *rdmatypes.RdmaNetConf
	conf, err = plugin.parseConf(args.StdinData, args.Args)
	if err != nil {
		return err
	}
	if conf.Args.CNI.Debug {
		setDebugMode()
	}

	log.Debug().Msgf("cmdAdd: args: %+v ", args)

	// Ensure RDMA-CNI was called as part of a chain, and parse PrevResult
	if conf.RawPrevResult == nil {
		return fmt.Errorf("RDMA-CNI is expected to be called as part of a plugin chain")
	}
	err = cniversion.ParsePrevResult(&conf.NetConf)
	if err != nil {
		return err
	}
	result, err := current.NewResultFromResult(conf.PrevResult)
	if err != nil {
		return err
	}
	log.Debug().Msgf("prev results: %+v", result)

	// Ensure RDMA subsystem mode
	err = plugin.ensureRdmaSystemMode()
	if err != nil {
		return err
	}

	// Delegate plugin may not add Device ID to the network configuration, if so,
	// attempt to derive it from PrevResult Mac address with some sysfs voodoo
	if conf.DeviceID == "" {
		if conf.DeviceID, err = plugin.deriveDeviceIDFromResult(result); err != nil {
			return err
		}
	}

	// Get original RDMA device name and desired container RDMA device name
	rdmaDev, origRdmaDev, err := plugin.getRDMADevice(result, conf.Args.CNI, conf.DeviceID)
	if err != nil {
		return fmt.Errorf("failed to get RDMA device for device ID %s: %w", conf.DeviceID, err)
	}

	// Move RDMA device to container namespace first, then rename it inside the container
	// namespace to avoid name collisions with devices of other pods in the default namespace.
	err = plugin.moveRdmaDevToNs(origRdmaDev, args.Netns)
	if err != nil {
		return fmt.Errorf("failed to move RDMA device %s to namespace. %w", origRdmaDev, err)
	}

	if err = plugin.setRdmaDevNameInNs(origRdmaDev, rdmaDev, args.Netns); err != nil {
		// Rename failed in the container namespace, move the device back under its original name
		if restoreErr := plugin.moveRdmaDevFromNs(origRdmaDev, args.Netns); restoreErr != nil {
			return fmt.Errorf(
				"failed to set RDMA device %s name to %s: %w (also failed to restore namespace: %v)",
				origRdmaDev, rdmaDev, err, restoreErr)
		}
		return fmt.Errorf("failed to set RDMA device %s name to %s: %w", origRdmaDev, rdmaDev, err)
	}

	// Save RDMA state
	state := rdmatypes.NewRdmaNetState()
	state.DeviceID = conf.DeviceID
	state.SandboxRdmaDevName = origRdmaDev
	state.ContainerRdmaDevName = rdmaDev
	pRef := plugin.stateCache.GetStateRef(conf.Name, args.ContainerID, args.IfName)
	err = plugin.stateCache.Save(pRef, &state)
	if err != nil {
		// Restore RDMA dev original name and move it back to current namespace
		restoreErr := plugin.restoreRdmaDev(&state, args.Netns)
		if restoreErr != nil {
			return fmt.Errorf(
				"save to cache failed %v, failed while restoring namespace for RDMA device %s. %v",
				err, rdmaDev, restoreErr)
		}
		return err
	}
	return types.PrintResult(result, conf.CNIVersion)
}

func (plugin *rdmaCniPlugin) CmdCheck(args *skel.CmdArgs) error {
	log.Info().Msgf("cmdCheck() not Implemented. args: %v ", args)
	return nil
}

func (plugin *rdmaCniPlugin) CmdDel(args *skel.CmdArgs) error {
	log.Info().Msgf("RDMA-CNI: cmdDel")
	conf, err := plugin.parseConf(args.StdinData, args.Args)
	if err != nil {
		return err
	}
	if conf.Args.CNI.Debug {
		setDebugMode()
	}
	log.Debug().Msgf("CmdDel() args: %v ", args)

	// Load RDMA device state from cache
	rdmaState := rdmatypes.RdmaNetState{}
	pRef := plugin.stateCache.GetStateRef(conf.Name, args.ContainerID, args.IfName)
	err = plugin.stateCache.Load(pRef, &rdmaState)
	if err != nil {
		log.Warn().Msgf("failed to load cache entry(%q). it may have been deleted by a previous CMD_DEL call. %v", pRef, err)
		return nil
	}

	// An exited container may no longer have a namespace, but its cached state
	// still needs to be removed.
	if args.Netns != "" {
		err = plugin.restoreRdmaDev(&rdmaState, args.Netns)
		if err != nil {
			return fmt.Errorf(
				"failed to restore RDMA device %s to default namespace: %w", rdmaState.ContainerRdmaDevName, err)
		}
	} else if rdmaState.ContainerRdmaDevName != rdmaState.SandboxRdmaDevName {
		// If the container namespace is already gone, the kernel has moved the RDMA device back
		// to the default namespace under its container name. Restore its original name best-effort
		// so DEL can still complete and clean up the cache.
		if renameErr := plugin.rdmaManager.SetRdmaDevName(
			rdmaState.ContainerRdmaDevName, rdmaState.SandboxRdmaDevName); renameErr != nil {
			log.Warn().Msgf("failed to restore RDMA device %s name to %s in default namespace: %v",
				rdmaState.ContainerRdmaDevName, rdmaState.SandboxRdmaDevName, renameErr)
		}
	}

	err = plugin.stateCache.Delete(pRef)
	if err != nil {
		log.Warn().Msgf("failed to delete cache entry(%q). %v", pRef, err)
	}
	return nil
}

// restoreRdmaDev renames the RDMA device back to its original name inside the pod
// namespace and moves it back to the default (current) namespace.
func (plugin *rdmaCniPlugin) restoreRdmaDev(rdmaState *rdmatypes.RdmaNetState, nsPath string) error {
	renameErr := plugin.setRdmaDevNameInNs(
		rdmaState.ContainerRdmaDevName, rdmaState.SandboxRdmaDevName, nsPath)
	if renameErr != nil {
		if !errors.Is(renameErr, rdma.ErrRdmaLinkNotFound) {
			return renameErr
		}
		// Device may have already been renamed back by a previous CmdDel attempt
		// that failed while moving it out of the pod namespace. Proceed to move it
		// back under its original name (fails if that name is absent as well).
		log.Debug().Msgf("RDMA device %s not found in namespace %s, trying original name %s",
			rdmaState.ContainerRdmaDevName, nsPath, rdmaState.SandboxRdmaDevName)
	}
	return plugin.moveRdmaDevFromNs(rdmaState.SandboxRdmaDevName, nsPath)
}

// setRdmaDevNameInNs sets the RDMA device name from rdmaDev to name inside the given network namespace.
func (plugin *rdmaCniPlugin) setRdmaDevNameInNs(rdmaDev, name, nsPath string) error {
	if rdmaDev == name || name == "" {
		return nil
	}

	targetNs, err := plugin.nsManager.GetNS(nsPath)
	if err != nil {
		return fmt.Errorf("failed to open network namespace %s: %v", nsPath, err)
	}
	defer targetNs.Close()

	err = targetNs.Do(func(_ ns.NetNS) error {
		return plugin.rdmaManager.SetRdmaDevName(rdmaDev, name)
	})
	if err != nil {
		return fmt.Errorf("failed to set RDMA device %s name to %s: %w", rdmaDev, name, err)
	}
	return nil
}

// getRDMADevice returns the desired RDMA device name in the container and its original name in the default namespace.
// The desired name is args.RDMADeviceName if provided, otherwise derived from the interface name with rdmaDevPrefix.
func (plugin *rdmaCniPlugin) getRDMADevice(prev *current.Result,
	args rdmatypes.RdmaCNIArgs, deviceID string) (string, string, error) {
	var rdmaDevs []string
	if utils.IsPCIAddress(deviceID) {
		rdmaDevs = plugin.rdmaManager.GetRdmaDevsForPciDev(deviceID)
		if len(rdmaDevs) == 0 {
			return "", "", errors.New("no RDMA devices found")
		}
	} else {
		rdmaDevs = plugin.rdmaManager.GetRdmaDevsForAuxDev(deviceID)
		if len(rdmaDevs) == 0 {
			return "", "", errors.New("no RDMA devices found")
		}
	}

	if len(rdmaDevs) != 1 {
		// Expecting exactly one RDMA device
		return "", "", fmt.Errorf(
			"discovered more than one RDMA device %v. Unsupported state", rdmaDevs)
	}
	origRdmaDev := rdmaDevs[0]
	targetRdmaDev := origRdmaDev

	// use CNI interface name or user provided name as the RDMA device name
	if prev != nil && len(prev.Interfaces) > 0 && prev.Interfaces[0] != nil && prev.Interfaces[0].Name != "" {
		targetRdmaDev = rdmaDevPrefix + prev.Interfaces[0].Name
	}
	if args.RDMADeviceName != "" {
		targetRdmaDev = args.RDMADeviceName
	}
	if len(targetRdmaDev) > maxRdmaDevNameLen || strings.ContainsAny(targetRdmaDev, "/\x00") {
		return "", "", fmt.Errorf("invalid RDMA device name %q", targetRdmaDev)
	}

	return targetRdmaDev, origRdmaDev, nil
}

func setupLogging() {
	zerolog.SetGlobalLevel(logLevel)
	log.Logger = log.Output(zerolog.ConsoleWriter{
		Out:        os.Stderr,
		TimeFormat: zerolog.TimeFieldFormat,
		NoColor:    true})
}

func setDebugMode() {
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
}

func printVersionString() string {
	return fmt.Sprintf("rdma-cni cni version:%s, commit:%s, date:%s", version, commit, date)
}

func main() {
	// Init command line flags to clear vendor packages' flags, especially in init()
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)

	// add version flag
	versionOpt := false
	flag.BoolVar(&versionOpt, "version", false, "Show application version")
	flag.BoolVar(&versionOpt, "v", false, "Show application version")
	flag.Parse()
	if versionOpt {
		fmt.Printf("%s\n", printVersionString())
		return
	}

	setupLogging()
	plugin := rdmaCniPlugin{
		rdmaManager: rdma.NewRdmaManager(),
		nsManager:   newNsManager(),
		stateCache:  cache.NewStateCache(),
	}
	skel.PluginMainFuncs(
		skel.CNIFuncs{
			Add:   plugin.CmdAdd,
			Check: plugin.CmdCheck,
			Del:   plugin.CmdDel,
		},
		cniversion.All, "")
}
