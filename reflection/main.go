package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/Workiva/go-datastructures/bitarray"
	"github.com/h31/Reflection/qBT"
	"github.com/h31/Reflection/transmission"
	"github.com/ricochet2200/go-disk-usage/du"
	log "github.com/sirupsen/logrus"
	"io/ioutil"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	verbose          = flag.Bool("verbose", false, "Enable verbose output")
	debug            = flag.Bool("debug", false, "Enable debug output")
	apiAddr          = flag.String("api-addr", "http://localhost:8080/", "qBittorrent API address")
	port             = flag.Uint("port", 9091, "Transmission RPC port")
	cacheTimeout     = flag.Uint("cache-timeout", 15, "Cache timeout (in seconds)")
	disableKeepAlive = flag.Bool("disable-keep-alive", false, "Disable HTTP Keep-Alive in requests (may be necessary for older qBittorrent versions)")
	useSync          = flag.Bool("sync", true, "Use Sync endpoint (recommended)")
	qbtTimeout       = flag.Duration("qbt-timeout", 30*time.Second, "Give up on a qBittorrent request after this long (0 = never)")
)

func init() {
	flag.BoolVar(verbose, "v", false, "")
	flag.BoolVar(debug, "d", false, "")
	flag.StringVar(apiAddr, "r", "http://localhost:8080/", "")
	flag.UintVar(port, "p", 9091, "")
}

var deprecatedFields = map[string]struct{}{
	"announceUrl":       {},
	"announceResponse":  {},
	"seeders":           {},
	"leechers":          {},
	"downloadLimitMode": {},
	"uploadLimitMode":   {},
	"nextAnnounceTime":  {},
}

type argumentValue int

const (
	ARGUMENT_NOT_SET argumentValue = iota
	ARGUMENT_TRUE    argumentValue = iota
	ARGUMENT_FALSE   argumentValue = iota
)

type additionalArguments struct {
	sequentialDownload   argumentValue
	firstLastPiecesFirst argumentValue
	skipChecking         argumentValue
}

var qBTConn qBT.Connection

func IsFieldDeprecated(field string) bool {
	_, ok := deprecatedFields[field]
	return ok
}

//func parseIDsArgument(args *json.RawMessage) []*qBT.TorrentInfo {
//	allIds := parseIDsField(args)
//	filtered := make([]qBT.ID, 0)
//	for _, id := range allIds {
//		if qBTConn.TorrentsList.ByID(id) != nil {
//			filtered = append(filtered, id)
//		}
//	}
//	return filtered
//}

func parseIDsField(args *json.RawMessage) qBT.TorrentInfoList {
	qBTConn.UpdateTorrentsList()

	if args == nil {
		log.Debug("No IDs provided")
		return qBTConn.TorrentsList.Slice()
	}

	var ids interface{}
	err := json.Unmarshal(*args, &ids)
	Check(err)

	switch ids := ids.(type) {
	case float64:
		log.Debug("Query a single ID")
		return []*qBT.TorrentInfo{qBTConn.TorrentsList.ByID(qBT.ID(ids))}
	case []interface{}:
		log.Debug("Query an ID list of length ", len(ids))
		result := make([]*qBT.TorrentInfo, len(ids))
		for i, value := range ids {
			switch id := value.(type) {
			case float64:
				result[i] = qBTConn.TorrentsList.ByID(qBT.ID(id))
			case string:
				hash := qBT.Hash(id)
				result[i] = qBTConn.TorrentsList.ByHash(hash)
			}
			if result[i] == nil {
				panic("hash not found")
			}
		}
		return result
	case string:
		if ids != "recently-active" {
			panic("Unsupported ID type: " + ids)
		}
		log.Debug("Query recently-active")
		if *useSync {
			return qBTConn.TorrentsList.GetActive()
		} else {
			return qBTConn.TorrentsList.Slice()
		}
	default:
		log.Panicf("Unknown ID type: %s", ids)
		panic("Unknown ID type")
	}
}

func parseActionArgument(args json.RawMessage) qBT.TorrentInfoList {
	var req struct {
		Ids json.RawMessage
	}
	err := json.Unmarshal(args, &req)
	Check(err)

	return parseIDsField(&req.Ids)
}

func MapTorrentList(dst JsonMap, src *qBT.TorrentInfo) {
	for key, value := range transmission.TorrentGetBase {
		dst[key] = value
	}
	dst["hashString"] = src.Hash
	convertedName := EscapeString(src.Name)
	dst["name"] = convertedName
	dst["addedDate"] = src.Added_on
	dst["startDate"] = src.Added_on // TODO
	dst["doneDate"] = src.Completion_on
	dst["sizeWhenDone"] = src.Size
	dst["totalSize"] = src.Total_size
	dst["downloadDir"] = EscapeString(src.Save_path)
	dst["rateDownload"] = src.Dlspeed
	dst["rateUpload"] = src.Upspeed
	dst["uploadRatio"] = src.Ratio
	if src.Eta >= 0 {
		dst["eta"] = src.Eta
	} else {
		dst["eta"] = -1
	}
	dst["status"] = qBTStateToTransmissionStatus(src.State)
	if dst["status"] == TR_STATUS_CHECK {
		dst["recheckProgress"] = src.Progress
	} else {
		dst["recheckProgress"] = 0
	}
	dst["error"], dst["errorString"] = torrentError(src)
	dst["isStalled"] = qBTStateToTransmissionStalled(src.State)
	dst["percentDone"] = src.Progress
	dst["peersGettingFromUs"] = src.Num_leechs
	dst["peersSendingToUs"] = src.Num_seeds
	dst["leftUntilDone"] = float64(src.Size) * (1 - src.Progress)
	dst["desiredAvailable"] = float64(src.Size) * (1 - src.Progress) // TODO
	dst["haveUnchecked"] = 0                                         // TODO
	
	// Map qBT category and tags to Transmission labels
	labels := []string{}
	if src.Category != "" {
		labels = append(labels, src.Category)
	}
	if src.Tags != "" {
		for _, tag := range strings.Split(src.Tags, ",") {
			tag = strings.TrimSpace(tag)
			if tag != "" {
				labels = append(labels, tag)
			}
		}
	}
	dst["labels"] = labels

	dst["uploadLimited"] = src.Up_limit > 0
	dst["uploadLimit"] = toKB(src.Up_limit)
	dst["downloadLimited"] = src.Dl_limit > 0
	dst["downloadLimit"] = toKB(src.Dl_limit)
	dst["seedRatioMode"], dst["seedRatioLimit"] = limitToTR(src.Ratio_limit)
	idleMode, idleLimit := limitToTR(float64(src.Inactive_seeding_time_limit))
	dst["seedIdleMode"], dst["seedIdleLimit"] = idleMode, int(idleLimit)
	if src.Priority > 0 {
		dst["queuePosition"] = src.Priority - 1 // qBittorrent counts from 1
	}
	
	if src.State == "metaDL" {
		dst["metadataPercentComplete"] = 0
	} else {
		dst["metadataPercentComplete"] = 1
	}
}

const TR_STAT_OK = 0
const TR_STAT_TRACKER_WARNING = 1
const TR_STAT_TRACKER_ERROR = 2
const TR_STATUS_LOCAL_ERROR = 3

func qBTStateToTransmissionError(state string) int {
	if state == "error" || state == "missingFiles" {
		return TR_STATUS_LOCAL_ERROR // TR_STAT_LOCAL_ERROR
	} else {
		return TR_STAT_OK // TR_STAT_OK
	}
}

// torrentError gives Transmission's error code and a general description.
// TorrentGet replaces the description with the tracker's own message.
func torrentError(src *qBT.TorrentInfo) (int, string) {
	if code := qBTStateToTransmissionError(src.State); code != TR_STAT_OK {
		if src.State == "missingFiles" {
			return code, "Files are missing"
		}
		return code, "qBittorrent reports an error for this torrent"
	}
	switch {
	case src.Has_tracker_error:
		return TR_STAT_TRACKER_ERROR, "Tracker error"
	case src.Has_other_announce_error:
		return TR_STAT_TRACKER_ERROR, "Tracker is not working"
	case src.Has_tracker_warning:
		return TR_STAT_TRACKER_WARNING, "Tracker warning"
	}
	return TR_STAT_OK, ""
}

// trackerMessage returns the message of the first failing tracker, or for a
// mere warning the first message of any tracker ("" if there is none).
func trackerMessage(trackers []qBT.PropertiesTrackers, code int) string {
	for _, tracker := range trackers {
		if isPseudoTracker(tracker.Url) || tracker.Msg == "" {
			continue
		}
		if trackerFailed(tracker.Status) || code == TR_STAT_TRACKER_WARNING {
			return tracker.Msg
		}
	}
	return ""
}

// trackerFailed: 4 = not working, 5 = tracker error, 6 = unreachable.
func trackerFailed(status int) bool {
	return status >= 4 && status <= 6
}

func qBTStateToTransmissionStalled(state string) bool {
	switch state {
	case "stalledDL", "stalledUP":
		return true
	default:
		return false
	}
}

const TR_STATUS_STOPPED = 0
const TR_STATUS_CHECK = 2
const TR_STATUS_DOWNLOAD_WAIT = 3
const TR_STATUS_DOWNLOAD = 4
const TR_STATUS_SEED_WAIT = 5
const TR_STATUS_SEED = 6

func qBTStateToTransmissionStatus(state string) int {
	switch state {
	case "pausedUP", "pausedDL":
		return TR_STATUS_STOPPED // TR_STATUS_STOPPED
	case "checkingUP", "checkingDL":
		return TR_STATUS_CHECK // TR_STATUS_CHECK
	case "queuedDL":
		return TR_STATUS_DOWNLOAD_WAIT // TR_STATUS_DOWNLOAD_WAIT
	case "downloading", "stalledDL", "forceDL":
		return TR_STATUS_DOWNLOAD // TR_STATUS_DOWNLOAD
	case "queuedUP":
		return TR_STATUS_SEED_WAIT // TR_STATUS_SEED_WAIT
	case "uploading", "stalledUP", "forcedUP":
		return TR_STATUS_SEED // TR_STATUS_SEED
	case "error", "missingFiles":
		return TR_STATUS_STOPPED // TR_STATUS_STOPPED
	default:
		return TR_STATUS_STOPPED // TR_STATUS_STOPPED
	}
}

func MapPieceStates(dst JsonMap, pieces []byte) {
	bits := bitarray.NewSparseBitArray()

	for i, value := range pieces {
		if value == 2 {
			bits.SetBit(uint64(i))
		}
	}

	serialized, _ := bitarray.Marshal(bits)

	dst["pieces"] = base64.StdEncoding.EncodeToString(serialized)
}

func MakePiecesBitArray(total, have int) string {
	if (total < 0) || (have < 0) {
		return "" // Empty array
	}
	arrLen := uint(math.Ceil(float64(total) / 8))
	arr := make([]byte, arrLen)

	fullBytes := uint(math.Floor(float64(have) / 8))
	for i := uint(0); i < fullBytes; i++ {
		arr[i] = math.MaxUint8
	}
	for i := uint(0); i < (uint(have) - fullBytes*8); i++ {
		arr[fullBytes] |= 128 >> i
	}

	return base64.StdEncoding.EncodeToString(arr)
}

func isMn(r rune) bool {
	return unicode.Is(unicode.Mn, r) // Mn: nonspacing marks
}

type escapedString string

func (s escapedString) MarshalJSON() ([]byte, error) {
	return []byte(strconv.QuoteToASCII(string(s))), nil
}

func EscapeString(in string) escapedString {
	return escapedString(in)
}

func boolToYesNo(value bool) string {
	if value {
		return "yes"
	} else {
		return "no"
	}
}

func addPropertiesToCommentField(dst JsonMap, torrentItem *qBT.TorrentInfo, propGeneral qBT.PropertiesGeneral) {
	dst["comment"] = fmt.Sprintf("%s\n"+
		" ----- \n"+
		"Sequential download: %s\n"+
		"First and last pieces first: %s", propGeneral.Comment,
		boolToYesNo(torrentItem.Seq_dl), boolToYesNo(torrentItem.F_l_piece_prio))
}

func MapPropsGeneral(dst JsonMap, propGeneral qBT.PropertiesGeneral) {
	dst["pieceSize"] = propGeneral.Piece_size
	dst["pieceCount"] = propGeneral.Pieces_num
	dst["addedDate"] = propGeneral.Addition_date
	dst["startDate"] = propGeneral.Addition_date // TODO
	dst["dateCreated"] = propGeneral.Creation_date
	dst["creator"] = propGeneral.Created_by
	dst["doneDate"] = propGeneral.Completion_date
	dst["totalSize"] = propGeneral.Total_size
	dst["haveValid"] = propGeneral.Piece_size * propGeneral.Pieces_have
	dst["downloadedEver"] = propGeneral.Total_downloaded
	dst["uploadedEver"] = propGeneral.Total_uploaded
	dst["peersConnected"] = propGeneral.Peers
	dst["peersFrom"] = struct {
		fromCache    int
		fromDht      int
		fromIncoming int
		fromLdp      int
		fromLtep     int
		fromPex      int
		fromTracker  int
	}{
		fromTracker: propGeneral.Peers,
	}
	dst["corruptEver"] = propGeneral.Total_wasted

	// Speed limits come from the torrent list (MapTorrentList).

	dst["maxConnectedPeers"] = propGeneral.Nb_connections_limit
	dst["peer-limit"] = propGeneral.Nb_connections_limit // TODO: What's it?
}

func MapPropsPeers(dst JsonMap, hash qBT.Hash) {
	url := qBTConn.MakeRequestURLWithParam("sync/torrentPeers", map[string]string{"hash": string(hash), "rid": "0"})
	torrents := qBTConn.DoGET(url)

	log.Debug(string(torrents))
	var resp struct {
		//Peers map[string]qBT.PeerInfo
		Peers map[string]qBT.PeerInfo
	}
	err := json.Unmarshal(torrents, &resp)
	Check(err)
	//var trPeers []transmission.PeerInfo
	trPeers := make([]transmission.PeerInfo, 0)

	for _, peer := range resp.Peers {
		clientName := EscapeString(peer.Client)
		country := EscapeString(peer.Country)
		trPeers = append(trPeers, transmission.PeerInfo{
			RateToPeer:   peer.Up_speed,
			RateToClient: peer.Dl_speed,
			ClientName:   clientName,
			FlagStr:      peer.Flags,
			Country:      country,
			Address:      peer.IP,
			Progress:     peer.Progress,
			Port:         peer.Port,
		})
	}

	dst["peers"] = trPeers
}

func isPseudoTracker(url string) bool {
	return strings.HasPrefix(url, "** [")
}

func MapPropsTrackers(dst JsonMap, trackers []qBT.PropertiesTrackers) {
	trackersList := make([]JsonMap, 0)

	id := 0
	for _, value := range trackers {
		if isPseudoTracker(value.Url) {
			continue
		}
		tracker := make(JsonMap)
		tracker["announce"] = value.Url
		tracker["id"] = id
		tracker["scrape"] = value.Url
		tracker["tier"] = 0 // TODO
		trackersList = append(trackersList, tracker)
		id++
	}

	dst["trackers"] = trackersList
}

func MapPropsTrackerStats(dst JsonMap, trackers []qBT.PropertiesTrackers, torrentInfo *qBT.TorrentInfo) {
	trackerStats := make([]JsonMap, 0)

	id := 0
	for _, value := range trackers {
		if isPseudoTracker(value.Url) {
			continue
		}
		stat := make(JsonMap)
		for key, value := range transmission.TrackerStatsTemplate {
			stat[key] = value
		}
		stat["announce"] = value.Url
		stat["host"] = value.Url
		stat["leecherCount"] = torrentInfo.Num_incomplete
		stat["seederCount"] = torrentInfo.Num_complete
		stat["downloadCount"] = torrentInfo.Num_complete                                      // TODO: Find a more accurate source
		stat["lastAnnouncePeerCount"] = torrentInfo.Num_complete + torrentInfo.Num_incomplete // TODO: Is it correct?
		stat["lastAnnounceResult"] = decodeTrackerStatus(value.Status)
		if trackerFailed(value.Status) && value.Msg != "" {
			stat["lastAnnounceResult"] = value.Msg
		}
		stat["lastAnnounceSucceeded"] = value.Status == 2
		stat["hasAnnounced"] = value.Status == 2 || trackerFailed(value.Status)
		stat["id"] = id
		stat["scrape"] = ""
		stat["tier"] = 0 // TODO
		trackerStats = append(trackerStats, stat)
		id++
	}

	dst["trackerStats"] = trackerStats
}

func decodeTrackerStatus(status int) string {
	switch status {
	case 0:
		return "Tracker is disabled"
	case 1:
		return "Tracker has not been contacted yet"
	case 2:
		return "Tracker has been contacted and is working"
	case 3:
		return "Tracker is updating"
	case 4:
		return "Tracker has been contacted, but it is not working (or doesn't send proper replies)"
	case 5:
		return "Tracker returned an error"
	case 6:
		return "Tracker is unreachable"
	default:
		return "Unknown status"
	}
}

func MapPropsFiles(dst JsonMap, filesInfo []qBT.PropertiesFiles) {
	fileNum := len(filesInfo)
	files := make([]JsonMap, fileNum)
	fileStats := make([]JsonMap, fileNum)
	priorities := make([]int, fileNum)
	wanted := make([]int, fileNum)
	for i, value := range filesInfo {
		files[i] = make(JsonMap)
		fileStats[i] = make(JsonMap)

		files[i]["bytesCompleted"] = float64(value.Size) * value.Progress
		files[i]["length"] = value.Size
		convertedName := EscapeString(value.Name)
		files[i]["name"] = convertedName

		fileStats[i]["bytesCompleted"] = float64(value.Size) * value.Progress
		if value.Priority == 0 {
			fileStats[i]["wanted"] = false
			wanted[i] = 0
		} else {
			fileStats[i]["wanted"] = true
			wanted[i] = 1
		}
		fileStats[i]["priority"] = 0 // TODO
		priorities[i] = 0            // TODO
	}

	dst["files"] = files
	dst["fileStats"] = fileStats
	dst["priorities"] = priorities
	dst["wanted"] = wanted
}

var propsCache = Cache{Timeout: 15 * time.Second}
var trackersCache = Cache{Timeout: 15 * time.Second}

// One extra request per failing torrent, so keep the messages for longer.
var trackerMessageCache = Cache{Timeout: 60 * time.Second}

func TorrentGet(args json.RawMessage) (JsonMap, string) {
	var req transmission.GetRequest
	err := json.Unmarshal(args, &req)
	Check(err)

	torrents := parseIDsField(req.Ids)
	severalIDsRequired := len(torrents) > 1
	fields := req.Fields
	filesNeeded := false
	trackersNeeded := false
	trackerStatsNeeded := false
	peersNeeded := false
	propsGeneralNeeded := false
	piecesNeeded := false
	errorStringNeeded := Any(fields, "errorString")
	for _, field := range fields {
		additionalRequestsNeeded := true
		switch field {
		case "files", "fileStats", "priorities", "wanted":
			filesNeeded = true
		case "trackers":
			trackersNeeded = true
		case "trackerStats":
			trackerStatsNeeded = true
		case "peers":
			peersNeeded = true
		case "pieceSize", "pieceCount",
			"comment", "dateCreated", "creator",
			"haveValid", "downloadedEver",
			"uploadedEver", "peersConnected", "peersFrom",
			"corruptEver", "maxConnectedPeers", "peer-limit":
			propsGeneralNeeded = true
		case "pieces":
			piecesNeeded = true
		default:
			additionalRequestsNeeded = false
		}
		if additionalRequestsNeeded && severalIDsRequired {
			log.Info("Field which caused a full torrent scan (slow op!): " + field)
		}
	}

	resultList := make([]JsonMap, len(torrents))
	for i, torrentItem := range torrents {
		translated := make(JsonMap)

		hash := torrentItem.Hash
		id := torrentItem.Id

		MapTorrentList(translated, torrentItem) // TODO: Make it conditional too

		if propsGeneralNeeded {
			log.WithField("id", id).WithField("hash", hash).Debug("Props required")
			propsCache.GetOrFill(hash, translated, severalIDsRequired, func(dest JsonMap) {
				propGeneral := qBTConn.GetPropsGeneral(hash)
				MapPropsGeneral(dest, propGeneral)
				addPropertiesToCommentField(dest, torrentItem, propGeneral)
			})
		}
		if trackersNeeded || trackerStatsNeeded {
			log.WithField("id", id).WithField("hash", hash).Debug("Trackers required")
			trackersCache.GetOrFill(hash, translated, severalIDsRequired, func(dest JsonMap) {
				trackers := qBTConn.GetPropsTrackers(hash)
				MapPropsTrackers(dest, trackers)
				MapPropsTrackerStats(dest, trackers, torrentItem)
			})
		}
		if code := translated["error"]; errorStringNeeded &&
			(code == TR_STAT_TRACKER_ERROR || code == TR_STAT_TRACKER_WARNING) {
			general := translated["errorString"]
			trackerMessageCache.GetOrFill(hash, translated, true, func(dest JsonMap) {
				dest["errorString"] = general
				if msg := trackerMessage(qBTConn.GetPropsTrackers(hash), code.(int)); msg != "" {
					dest["errorString"] = EscapeString(msg)
				}
			})
		}
		if piecesNeeded {
			log.WithField("id", id).WithField("hash", hash).Debug("Pieces required")
			pieces := qBTConn.GetPiecesStates(hash)
			MapPieceStates(translated, pieces)
		}
		if filesNeeded {
			log.WithField("id", id).WithField("hash", hash).Debug("Files required")
			files := qBTConn.GetPropsFiles(hash)
			MapPropsFiles(translated, files)
		}
		if peersNeeded {
			log.WithField("id", id).WithField("hash", hash).Debug("Peers required")
			MapPropsPeers(translated, hash)
		}

		translated["id"] = id
		if torrentItem.Priority > 0 { // qBittorrent queueing on: its real position
			translated["queuePosition"] = torrentItem.Priority - 1
		} else { // queueing off: list order, as before
			translated["queuePosition"] = i + 1
		}
		// TODO: Check it once
		for _, field := range fields {
			if _, ok := translated[field]; !ok {
				if !IsFieldDeprecated(field) {
					log.Warn("Unsupported field (skipping): ", field)
					// Skip unsupported fields instead of panicking
				}
			}
		}
		for translatedField := range translated {
			if !Any(fields, translatedField) {
				// Remove unneeded fields
				delete(translated, translatedField)
			}
		}
		resultList[i] = translated
	}
	response := JsonMap{"torrents": resultList}
	addRemovedList(req.Ids, response)
	return response, "success"
}

func addRemovedList(idsField *json.RawMessage, resp JsonMap) {
	if idsField == nil {
		return
	}
	var ids interface{}
	err := json.Unmarshal(*idsField, &ids)
	Check(err)

	switch ids.(type) {
	case string:
		resp["removed"] = qBTConn.TorrentsList.GetRemoved()
	}
}

func qBTEncryptionToTR(enc int) (res string) {
	switch enc {
	case 0:
		return "preferred"
	case 1:
		return "required"
	default:
		return "tolerated"
	}
}

func SessionGet() (JsonMap, string) {
	session := make(JsonMap)
	for key, value := range transmission.SessionGetBase {
		session[key] = value
	}

	prefs := qBTConn.GetPreferences()
	session["download-dir"] = prefs.Save_path
	// qBittorrent: bytes/s, 0 (or -1) = no limit. Transmission: kB/s (speed-bytes
	// 1000) plus a separate on/off flag.
	session["speed-limit-down"] = toKB(int64(prefs.Dl_limit))
	session["speed-limit-up"] = toKB(int64(prefs.Up_limit))
	session["speed-limit-down-enabled"] = prefs.Dl_limit > 0
	session["speed-limit-up-enabled"] = prefs.Up_limit > 0
	session["alt-speed-down"] = toKB(int64(prefs.Alt_dl_limit))
	session["alt-speed-up"] = toKB(int64(prefs.Alt_up_limit))
	session["alt-speed-enabled"] = qBTConn.AltSpeedEnabled()

	session["peer-limit-global"] = prefs.Max_connec
	session["peer-limit-per-torrent"] = prefs.Max_connec_per_torrent
	session["peer-port"] = prefs.Listen_port
	session["seedRatioLimit"] = prefs.Max_ratio
	session["seedRatioLimited"] = prefs.Max_ratio_enabled
	session["peer-port-random-on-start"] = prefs.Random_port
	session["port-forwarding-enabled"] = prefs.Upnp
	session["utp-enabled"] = prefs.Enable_utp
	session["dht-enabled"] = prefs.Dht
	session["incomplete-dir"] = prefs.Temp_path
	session["incomplete-dir-enabled"] = prefs.Temp_path_enabled
	session["lpd-enabled"] = prefs.Lsd
	session["pex-enabled"] = prefs.Pex
	session["encryption"] = qBTEncryptionToTR(prefs.Encryption)
	session["download-queue-size"] = prefs.Max_active_downloads
	session["seed-queue-size"] = prefs.Max_active_uploads
	session["download-queue-enabled"] = prefs.Queueing_enabled
	session["seed-queue-enabled"] = prefs.Queueing_enabled
	session["download-dir"] = prefs.Save_path

	version := qBTConn.GetVersion()
	session["version"] = "2.94 (really qBT " + string(version) + ")"
	return session, "success"
}

func FreeSpace(args json.RawMessage) (JsonMap, string) {
	req := struct {
		Path string
	}{}
	err := json.Unmarshal(args, &req)
	Check(err)

	diskUsage := du.NewDiskUsage(req.Path)
	freeSpace := diskUsage.Available()

	log.WithField("path", req.Path).WithField("free space", freeSpace).Debug("Free space")

	return JsonMap{
		"path":       req.Path,
		"size-bytes": freeSpace,
	}, "success"
}

func SessionStats() (JsonMap, string) {
	session := make(JsonMap)
	for key, value := range transmission.SessionStatsTemplate {
		session[key] = value
	}

	torrentList := qBTConn.TorrentsList.AllItems()

	paused := 0
	active := 0
	all := len(torrentList)
	timeElapsed := 0

	for _, torrent := range torrentList {
		if qBTStateToTransmissionStatus(torrent.State) == TR_STATUS_STOPPED {
			paused++
		} else {
			active++
		}
	}

	info := qBTConn.GetTransferInfo()
	session["activeTorrentCount"] = active
	session["pausedTorrentCount"] = paused
	session["torrentCount"] = all
	session["downloadSpeed"] = info.Dl_info_speed
	session["uploadSpeed"] = info.Up_info_speed
	session["current-stats"].(map[string]int64)["downloadedBytes"] = info.Dl_info_data
	session["current-stats"].(map[string]int64)["uploadedBytes"] = info.Up_info_data
	session["current-stats"].(map[string]int64)["secondsActive"] = int64(timeElapsed)
	session["cumulative-stats"] = session["current-stats"]
	return session, "success"
}

func TorrentPause(args json.RawMessage) (JsonMap, string) {
	torrents := parseActionArgument(args)
	log.WithField("hashes", torrents.Hashes()).Debug("Stopping torrents")
	qBTConn.PostWithHashes("torrents/stop", torrents) // qBT 5.x: pause -> stop
	return JsonMap{}, "success"
}

func TorrentResume(args json.RawMessage) (JsonMap, string) {
	torrents := parseActionArgument(args)
	log.WithField("hashes", torrents.Hashes()).Debug("Starting torrents")

	qBTConn.PostWithHashes("torrents/start", torrents) // qBT 5.x: resume -> start
	return JsonMap{}, "success"
}

func TorrentRecheck(args json.RawMessage) (JsonMap, string) {
	torrents := parseActionArgument(args)
	log.WithField("hashes", torrents.Hashes()).Debug("Verifying torrents")

	qBTConn.PostWithHashes("torrents/recheck", torrents)
	return JsonMap{}, "success"
}

func TorrentDelete(args json.RawMessage) (JsonMap, string) {
	var req struct {
		Ids             json.RawMessage
		DeleteLocalData interface{} `json:"delete-local-data"`
	}
	err := json.Unmarshal(args, &req)
	Check(err)

	torrents := parseIDsField(&req.Ids)
	log.WithField("hashes", torrents.Hashes()).Warn("Going to remove torrents")

	joinedHashes := torrents.ConcatenateHashes()

	deleteFiles := parseDeleteFilesField(req.DeleteLocalData)

	params := map[string]string{"hashes": joinedHashes}

	if deleteFiles {
		log.Info("Going to remove torrents with files: ", joinedHashes)
		params["deleteFiles"] = "true"
	} else {
		log.Info("Going to remove torrents: ", joinedHashes)
		params["deleteFiles"] = "false"
	}
	// qBT 5.x requires POST for delete
	qBTConn.PostForm(qBTConn.MakeRequestURL("torrents/delete"), url.Values{
		"hashes":      {joinedHashes},
		"deleteFiles": {params["deleteFiles"]},
	})

	return JsonMap{}, "success"
}

func parseDeleteFilesField(deleteLocalData interface{}) bool {
	switch val := deleteLocalData.(type) {
	case bool:
		return val
	case float64:
		return val != 0
	default:
		return false // Default value
	}
}

func PutMIMEField(mime *multipart.Writer, fieldName string, value string) {
	urlsWriter, err := mime.CreateFormField(fieldName)
	Check(err)
	_, err = urlsWriter.Write([]byte(value))
	Check(err)
}

func AdditionalArgumentToString(value argumentValue) string {
	switch value {
	case ARGUMENT_NOT_SET:
		return "" // TODO
	case ARGUMENT_TRUE:
		return "true"
	case ARGUMENT_FALSE:
		return "false"
	default:
		return ""
	}
}

func UploadTorrent(metainfo *[]byte, urls *string, req *transmission.TorrentAddRequest, paused bool) {
	var buffer bytes.Buffer
	mime := multipart.NewWriter(&buffer)

	if metainfo != nil {
		mimeWriter, err := mime.CreateFormFile("torrents", "example.torrent")
		Check(err)
		mimeWriter.Write(*metainfo)
	}

	if urls != nil {
		PutMIMEField(mime, "urls", *urls)
	}

	if req.Download_dir != nil {
		extraArgs, strippedLocation, err := parseAdditionalLocationArguments(*req.Download_dir)
		Check(err)
		log.Debug("Stripped location is ", strippedLocation)

		if extraArgs.sequentialDownload != ARGUMENT_NOT_SET {
			log.Debug("Sequential download: ", AdditionalArgumentToString(extraArgs.sequentialDownload))
			PutMIMEField(mime, "sequentialDownload",
				AdditionalArgumentToString(extraArgs.sequentialDownload))
		}

		if extraArgs.firstLastPiecesFirst != ARGUMENT_NOT_SET {
			log.Debug("FirstLastPiecePrio: ", AdditionalArgumentToString(extraArgs.firstLastPiecesFirst))
			PutMIMEField(mime, "firstLastPiecePrio",
				AdditionalArgumentToString(extraArgs.firstLastPiecesFirst))
		}

		if extraArgs.skipChecking != ARGUMENT_NOT_SET {
			log.Debug("Skip checking: ", AdditionalArgumentToString(extraArgs.skipChecking))
			PutMIMEField(mime, "skip_checking",
				AdditionalArgumentToString(extraArgs.skipChecking))
		}

		PutMIMEField(mime, "savepath", strippedLocation)
	}

	if req.Labels != nil {
		category, tags := splitLabels(*req.Labels, qBTConn.Categories())
		if category != "" {
			PutMIMEField(mime, "category", category)
		}
		if len(tags) > 0 {
			PutMIMEField(mime, "tags", strings.Join(tags, ","))
		}
	}

	// qBittorrent 5 reads "stopped"; 4.x reads "paused". Send both.
	PutMIMEField(mime, "stopped", strconv.FormatBool(paused))
	PutMIMEField(mime, "paused", strconv.FormatBool(paused))
	mime.CreateFormField("cookie")
	mime.CreateFormField("label")

	mime.Close()

	qBTConn.DoPOST(qBTConn.MakeRequestURL("torrents/add"), mime.FormDataContentType(), &buffer)
	log.Debug("Torrent uploaded")
}

func ParseMagnetLink(link string) (newHash qBT.Hash, newName string) {
	path := strings.TrimPrefix(link, "magnet:?")
	params, err := url.ParseQuery(path)
	Check(err)
	log.WithFields(log.Fields{
		"params": params,
	}).Debug("Params decoded")
	trimmed := strings.TrimPrefix(params["xt"][0], "urn:btih:")
	newHash = qBT.Hash(strings.ToLower(trimmed))
	name, nameProvided := params["dn"]
	if nameProvided {
		newName = name[0]
	} else {
		newName = "Torrent name"
	}
	return
}

func ParseMetainfo(metainfo []byte) (newHash qBT.Hash, newName string) {
	var parsedMetaInfo MetaInfo
	parsedMetaInfo.ReadTorrentMetaInfoFile(bytes.NewBuffer(metainfo))

	log.WithFields(log.Fields{
		"len":  len(metainfo),
		"sha1": fmt.Sprintf("%x\n", sha1.Sum(metainfo)),
	}).Debug("Decoded metainfo")

	newHash = qBT.Hash(fmt.Sprintf("%x", parsedMetaInfo.InfoHash))
	newName = parsedMetaInfo.Info.Name
	return
}

func TorrentAdd(args json.RawMessage) (JsonMap, string) {
	var req transmission.TorrentAddRequest
	err := json.Unmarshal(args, &req)
	Check(err)

	qBTConn.UpdateTorrentsList()

	var newHash qBT.Hash
	var newName string

	paused := false
	if req.Paused != nil {
		if value, ok := (*req.Paused).(float64); ok {
			// Workaround: Transmission Remote GUI uses a number instead of a boolean
			log.Debug("Apply Transmission Remote GUI workaround")
			paused = value != 0
		}
		if value, ok := (*req.Paused).(bool); ok {
			paused = value
		}
	}

	if req.Metainfo != nil {
		log.Debug("Upload torrent from metainfo")
		metainfo, err := base64.StdEncoding.DecodeString(*req.Metainfo)
		Check(err)
		newHash, newName = ParseMetainfo(metainfo)
		UploadTorrent(&metainfo, nil, &req, paused)
	} else if req.Filename != nil {
		path := *req.Filename
		if strings.HasPrefix(path, "magnet:?") {
			newHash, newName = ParseMagnetLink(path)

			UploadTorrent(nil, &path, &req, paused)
		} else if strings.HasPrefix(path, "http") {
			metainfo := DoGetWithCookies(path, req.Cookies)

			newHash, newName = ParseMetainfo(metainfo)
			UploadTorrent(&metainfo, nil, &req, paused)
		}
	}

	log.WithFields(log.Fields{
		"hash": newHash,
		"name": newName,
	}).Debug("Attempting to add torrent")

	if torrent := qBTConn.TorrentsList.ByHash(newHash); torrent != nil {
		return JsonMap{
			"torrent-duplicate": JsonMap{
				"id":         torrent.Id,
				"name":       newName,
				"hashString": newHash,
			},
		}, "success"
	}

	var torrent *qBT.TorrentInfo
	for retries := 0; retries < 100; retries++ {
		time.Sleep(50 * time.Millisecond)
		qBTConn.UpdateTorrentsList()
		torrent = qBTConn.TorrentsList.ByHash(newHash)
		if torrent != nil {
			log.Debug("Found ID ", torrent.Id)
			break
		}

		log.Debug("Nothing was found, waiting...")
	}

	if torrent == nil {
		return JsonMap{}, "Torrent-add timeout"
	}

	log.WithFields(log.Fields{
		"hash": newHash,
		"id":   torrent.Id,
		"name": newName,
	}).Debug("New torrent")

	return JsonMap{
		"torrent-added": JsonMap{
			"id":         torrent.Id,
			"name":       newName,
			"hashString": newHash,
		},
	}, "success"
}

func TorrentSet(args json.RawMessage) (JsonMap, string) {
	var req struct {
		Ids            *json.RawMessage
		Files_wanted   *[]int    `json:"files-wanted"`
		Files_unwanted *[]int    `json:"files-unwanted"`
		Labels         *[]string `json:"labels"`
	}
	err := json.Unmarshal(args, &req)
	Check(err)

	var fields map[string]json.RawMessage
	Check(json.Unmarshal(args, &fields))
	var unsupported []string
	for name := range fields {
		switch name {
		case "ids", "files-wanted", "files-unwanted", "labels":
		case "uploadLimit", "uploadLimited", "downloadLimit", "downloadLimited",
			"seedRatioLimit", "seedRatioMode", "seedIdleLimit", "seedIdleMode":
		default:
			unsupported = append(unsupported, name)
		}
	}
	sort.Strings(unsupported)
	if len(unsupported) > 0 {
		unsupported = dropUnchangedTorrentFields(parseIDsField(req.Ids), fields, unsupported)
	}
	applyTorrentLimits(parseIDsField(req.Ids), fields)

	if req.Labels != nil {
		torrents := parseIDsField(req.Ids)
		category, tags := splitLabels(*req.Labels, qBTConn.Categories())
		log.WithFields(log.Fields{"category": category, "tags": tags}).Debug("Setting labels")
		qBTConn.SetCategory(torrents, category)
		qBTConn.ReplaceTags(torrents, tags)
	}

	if req.Files_wanted != nil || req.Files_unwanted != nil {
		torrents := parseIDsField(req.Ids)
		if len(torrents) != 1 {
			log.Error("Unsupported torrent-set request")
			return JsonMap{}, "Unsupported torrent-set request"
		}
		torrent := torrents[0]

		newFilesPriorities := make(map[int]int)
		if req.Files_wanted != nil {
			wanted := *req.Files_wanted
			for _, fileId := range wanted {
				newFilesPriorities[fileId] = 1 // Normal priority
			}
		}
		if req.Files_unwanted != nil {
			unwanted := *req.Files_unwanted
			for _, fileId := range unwanted {
				newFilesPriorities[fileId] = 0 // Do not download
			}
		}
		log.WithFields(log.Fields{
			"priorities": newFilesPriorities,
		}).Debug("New files priorities")

		for fileId, priority := range newFilesPriorities {
			params := url.Values{
				"hash":     {string(torrent.Hash)},
				"id":       {strconv.Itoa(fileId)},
				"priority": {strconv.Itoa(priority)},
			}
			qBTConn.PostForm(qBTConn.MakeRequestURL("torrents/filePrio"), params)
		}
	}

	if len(unsupported) > 0 {
		log.Warn("torrent-set: not supported: ", unsupported)
		return JsonMap{}, "not supported by Reflection: " + strings.Join(unsupported, ", ")
	}
	return JsonMap{}, "success"
}

// splitLabels maps Transmission labels onto qBittorrent: a label that names an
// existing category becomes the torrent's category, every other label a tag.
// No category label clears the category. Only one category fits, so a second
// category label is dropped. Matching ignores case; empty labels and
// duplicates are skipped.
func splitLabels(labels []string, categories []string) (category string, tags []string) {
	byLower := make(map[string]string, len(categories))
	for _, c := range categories {
		byLower[strings.ToLower(c)] = c
	}
	seen := map[string]bool{}
	for _, label := range labels {
		label = strings.TrimSpace(label)
		key := strings.ToLower(label)
		if label == "" || seen[key] {
			continue
		}
		seen[key] = true
		if c, isCategory := byLower[key]; isCategory {
			if category == "" {
				category = c
			} else {
				log.Warn("Only one category per torrent; ignoring label ", label)
			}
			continue
		}
		tags = append(tags, label)
	}
	return
}

var additionalArgumentsRegexp = regexp.MustCompile("([+\\-])([sfh]+)$")

func parseAdditionalLocationArguments(originalLocation string) (args additionalArguments, strippedLocation string, err error) {
	strippedLocation = additionalArgumentsRegexp.ReplaceAllLiteralString(originalLocation, "")
	submatches := additionalArgumentsRegexp.FindStringSubmatch(originalLocation)
	if len(submatches) == 0 {
		return
	}
	for _, c := range submatches[2] {
		flagValue := ARGUMENT_NOT_SET
		switch submatches[1] {
		case "+":
			flagValue = ARGUMENT_TRUE
		case "-":
			flagValue = ARGUMENT_FALSE
		default:
			err = errors.New("Unknown value: " + submatches[1])
			return
		}
		switch c {
		case 's':
			args.sequentialDownload = flagValue
		case 'f':
			args.firstLastPiecesFirst = flagValue
		case 'h':
			args.skipChecking = flagValue
		default:
			err = errors.New("Unknown value: " + submatches[1])
			return
		}
	}
	return
}

func TorrentSetLocation(args json.RawMessage) (JsonMap, string) {
	var req struct {
		Ids      *json.RawMessage
		Location *string     `json:"location"`
		Move     interface{} `json:"move"`
	}
	err := json.Unmarshal(args, &req)
	Check(err)

	log.Debug("New location: ", *req.Location)
	if req.Location == nil {
		return JsonMap{}, "Absent location field"
	}

	torrents := parseIDsField(req.Ids)

	/*var move bool // TODO: Move to a function
	switch val := req.Move.(type) {
	case bool:
		move = val
	case float64:
		move = (val != 0)
	}*/

	extraArgs, strippedLocation, err := parseAdditionalLocationArguments(*req.Location)
	Check(err)

	if extraArgs.firstLastPiecesFirst != ARGUMENT_NOT_SET {
		for _, torrent := range torrents {
			qBTConn.SetFirstLastPieceFirst(torrent.Hash, extraArgs.firstLastPiecesFirst == ARGUMENT_TRUE)
		}
	}

	if extraArgs.sequentialDownload != ARGUMENT_NOT_SET {
		for _, torrent := range torrents {
			qBTConn.SetSequentialDownload(torrent.Hash, extraArgs.sequentialDownload == ARGUMENT_TRUE)
		}
	}

	params := url.Values{
		"hashes":   {torrents.ConcatenateHashes()},
		"location": {strippedLocation},
	}
	qBTConn.PostForm(qBTConn.MakeRequestURL("torrents/setLocation"), params)

	return JsonMap{}, "success"
}

// safeHandler answers with a Transmission-style error instead of dropping the
// connection when anything inside a request fails (qBittorrent unreachable,
// timed out, or sent something unexpected).
func safeHandler(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Error("Request failed: ", rec)
			body, _ := json.Marshal(JsonMap{"result": fmt.Sprintf("error: %v", rec), "arguments": JsonMap{}})
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Write(body)
		}
	}()
	handler(w, r)
}

func handler(w http.ResponseWriter, r *http.Request) {
	var req transmission.RPCRequest
	reqBody, err := ioutil.ReadAll(r.Body)
	log.Debug("Got request ", string(reqBody))
	if err == nil {
		err = json.Unmarshal(reqBody, &req)
	}
	if err != nil || req.Method == "" {
		http.Error(w, "Bad request: expected a Transmission RPC JSON body with a method", http.StatusBadRequest)
		return
	}

	if !qBTConn.IsLoggedIn() {
		var authOK = false
		username, password, present := r.BasicAuth()
		if present {
			authOK = qBTConn.Login(username, password)
		} else {
			authOK = qBTConn.Login("", "")
		}
		if !authOK {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	var resp JsonMap
	var result string
	switch req.Method {
	case "session-get":
		resp, result = SessionGet()
	case "free-space":
		resp, result = FreeSpace(req.Arguments)
	case "torrent-get":
		resp, result = TorrentGet(req.Arguments)
	case "session-stats":
		resp, result = SessionStats()
	case "torrent-stop":
		resp, result = TorrentPause(req.Arguments)
	case "torrent-start":
		resp, result = TorrentResume(req.Arguments)
	case "torrent-start-now":
		resp, result = TorrentResume(req.Arguments)
	case "torrent-verify":
		resp, result = TorrentRecheck(req.Arguments)
	case "torrent-remove":
		resp, result = TorrentDelete(req.Arguments)
	case "torrent-add":
		resp, result = TorrentAdd(req.Arguments)
	case "torrent-set":
		resp, result = TorrentSet(req.Arguments)
	case "torrent-set-location":
		resp, result = TorrentSetLocation(req.Arguments)
	case "session-set":
		resp, result = SessionSet(req.Arguments)
	case "torrent-reannounce":
		torrents := parseActionArgument(req.Arguments)
		qBTConn.PostWithHashes("torrents/reannounce", torrents)
		resp, result = JsonMap{}, "success"
	case "queue-move-top", "queue-move-up", "queue-move-down", "queue-move-bottom":
		resp, result = QueueMove(req.Method, req.Arguments)
	default:
		log.Warn("Unsupported method: ", req.Method)
		resp, result = JsonMap{}, "method not supported by Reflection: "+req.Method
	}
	response := JsonMap{
		"result":    result,
		"arguments": resp,
	}
	if req.Tag != nil {
		response["tag"] = req.Tag
	}
	respBody, err := json.Marshal(response)
	Check(err)
	log.Debug("respBody: ", string(respBody))
	w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, err = w.Write(respBody)
	if err != nil {
		log.Debug("Write error (client disconnected?): ", err)
	}
}

func main() {
	flag.Parse()
	propsCache.Timeout = time.Duration(*cacheTimeout) * time.Second
	trackersCache.Timeout = time.Duration(*cacheTimeout) * time.Second

	switch {
	case *debug:
		log.SetLevel(log.DebugLevel)
	case *verbose:
		log.SetLevel(log.InfoLevel)
	default:
		log.SetLevel(log.WarnLevel)
	}
	var cl *http.Client
	if *disableKeepAlive {
		log.Info("Disabled HTTP keep-alive")
		tr := &http.Transport{
			DisableKeepAlives: true,
		}
		cl = &http.Client{Transport: tr, Timeout: *qbtTimeout}
	} else {
		cl = &http.Client{Timeout: *qbtTimeout}
	}
	qBTConn.Init(*apiAddr, cl, *useSync)

	http.HandleFunc("/transmission/rpc", safeHandler)
	http.HandleFunc("/rpc", safeHandler)
	http.Handle("/", http.FileServer(http.Dir("web/")))
	err := http.ListenAndServe(fmt.Sprintf(":%d", *port), nil)
	Check(err)
}

const kB = 1000 // session-get advertises speed-bytes = 1000

func toKB(bytesPerSec int64) int64 {
	if bytesPerSec <= 0 {
		return 0
	}
	return bytesPerSec / kB
}

// limitToTR turns a qBittorrent share limit (-2 global, -1 unlimited, else a
// value) into a Transmission mode (0 global, 1 this torrent, 2 unlimited).
func limitToTR(v float64) (mode int, limit float64) {
	switch {
	case v <= -2:
		return 0, 0
	case v < 0:
		return 2, 0
	}
	return 1, v
}

func trToLimit(mode int, limit float64) float64 {
	switch mode {
	case 0:
		return -2
	case 2:
		return -1
	}
	return limit
}

func fieldNumber(fields map[string]json.RawMessage, key string) (float64, bool) {
	raw, ok := fields[key]
	if !ok {
		return 0, false
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		var b bool // some clients send booleans for modes/flags
		Check(json.Unmarshal(raw, &b))
		if b {
			v = 1
		}
	}
	return v, true
}

func fieldBool(fields map[string]json.RawMessage, key string) (bool, bool) {
	raw, ok := fields[key]
	if !ok {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		var n float64
		Check(json.Unmarshal(raw, &n))
		b = n != 0
	}
	return b, true
}

// newSpeedLimit merges a Transmission (limit kB/s, enabled) change into a
// qBittorrent bytes/s limit. Returns the new limit (0 = unlimited).
func newSpeedLimit(current int64, fields map[string]json.RawMessage, limitKey, enabledKey string) int64 {
	if current < 0 {
		current = 0
	}
	enabled, value := current > 0, toKB(current)
	if b, ok := fieldBool(fields, enabledKey); ok {
		enabled = b
	}
	if n, ok := fieldNumber(fields, limitKey); ok {
		value = int64(n)
	}
	if !enabled || value <= 0 {
		return 0
	}
	return value * kB
}

// applyTorrentLimits applies per-torrent speed and share limits, batching
// torrents that end up with the same values into one qBittorrent call.
func applyTorrentLimits(torrents qBT.TorrentInfoList, fields map[string]json.RawMessage) {
	has := func(keys ...string) bool {
		for _, k := range keys {
			if _, ok := fields[k]; ok {
				return true
			}
		}
		return false
	}
	speed := has("uploadLimit", "uploadLimited", "downloadLimit", "downloadLimited")
	share := has("seedRatioLimit", "seedRatioMode", "seedIdleLimit", "seedIdleMode")
	if (!speed && !share) || len(torrents) == 0 {
		return
	}
	fresh := qBTConn.FreshTorrentInfo(torrents)

	up, down := map[int64]qBT.TorrentInfoList{}, map[int64]qBT.TorrentInfoList{}
	limits := map[qBT.ShareLimits]qBT.TorrentInfoList{}
	for _, t := range fresh {
		if has("uploadLimit", "uploadLimited") {
			if n := newSpeedLimit(t.Up_limit, fields, "uploadLimit", "uploadLimited"); n != max64(t.Up_limit, 0) {
				up[n] = append(up[n], t)
			}
		}
		if has("downloadLimit", "downloadLimited") {
			if n := newSpeedLimit(t.Dl_limit, fields, "downloadLimit", "downloadLimited"); n != max64(t.Dl_limit, 0) {
				down[n] = append(down[n], t)
			}
		}
		if share {
			cur := qBT.ShareLimits{
				Ratio: t.Ratio_limit, SeedingMinutes: t.Seeding_time_limit, InactiveMinutes: t.Inactive_seeding_time_limit,
				Mode: orDefault(t.Share_limits_mode), Action: orDefault(t.Share_limit_action),
			}
			next := cur
			mode, limit := limitToTR(cur.Ratio)
			if n, ok := fieldNumber(fields, "seedRatioMode"); ok {
				mode = int(n)
			}
			if n, ok := fieldNumber(fields, "seedRatioLimit"); ok {
				limit = n
			}
			next.Ratio = trToLimit(mode, limit)
			idleMode, idle := limitToTR(float64(cur.InactiveMinutes))
			if n, ok := fieldNumber(fields, "seedIdleMode"); ok {
				idleMode = int(n)
			}
			if n, ok := fieldNumber(fields, "seedIdleLimit"); ok {
				idle = n
			}
			next.InactiveMinutes = int(trToLimit(idleMode, idle))
			if next != cur {
				limits[next] = append(limits[next], t)
			}
		}
	}
	for n, ts := range up {
		qBTConn.SetTorrentSpeedLimit(ts, "Upload", n)
	}
	for n, ts := range down {
		qBTConn.SetTorrentSpeedLimit(ts, "Download", n)
	}
	for l, ts := range limits {
		qBTConn.SetShareLimits(ts, l)
	}
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func orDefault(s string) string {
	if s == "" {
		return "Default"
	}
	return s
}

// sameJSON compares a client-sent value with what Reflection reports.
func sameJSON(raw json.RawMessage, reported interface{}) bool {
	var a, b interface{}
	if json.Unmarshal(raw, &a) != nil {
		return false
	}
	data, err := json.Marshal(reported)
	if err != nil || json.Unmarshal(data, &b) != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}

// dropUnchangedTorrentFields removes fields Reflection can't change but whose
// value the client sent back unchanged (a Properties dialog sends everything).
func dropUnchangedTorrentFields(torrents qBT.TorrentInfoList, fields map[string]json.RawMessage, names []string) []string {
	var left []string
	for _, name := range names {
		unchanged := len(torrents) > 0
		for _, t := range torrents {
			reported := JsonMap{}
			MapTorrentList(reported, t)
			if name == "peer-limit" || name == "maxConnectedPeers" {
				MapPropsGeneral(reported, qBTConn.GetPropsGeneral(t.Hash))
			}
			if v, ok := reported[name]; !ok || !sameJSON(fields[name], v) {
				unchanged = false
				break
			}
		}
		if !unchanged {
			left = append(left, name)
		}
	}
	return left
}

// SessionSet applies global speed limits and the alternative-speed (turtle)
// switch. Other fields are accepted if unchanged, otherwise reported.
func SessionSet(args json.RawMessage) (JsonMap, string) {
	var fields map[string]json.RawMessage
	Check(json.Unmarshal(args, &fields))
	prefs := qBTConn.GetPreferences()

	changes := map[string]interface{}{}
	if _, a := fields["speed-limit-down"]; a || fields["speed-limit-down-enabled"] != nil {
		if n := newSpeedLimit(int64(prefs.Dl_limit), fields, "speed-limit-down", "speed-limit-down-enabled"); n != max64(int64(prefs.Dl_limit), 0) {
			changes["dl_limit"] = n
		}
	}
	if _, a := fields["speed-limit-up"]; a || fields["speed-limit-up-enabled"] != nil {
		if n := newSpeedLimit(int64(prefs.Up_limit), fields, "speed-limit-up", "speed-limit-up-enabled"); n != max64(int64(prefs.Up_limit), 0) {
			changes["up_limit"] = n
		}
	}
	if n, ok := fieldNumber(fields, "alt-speed-down"); ok && int64(n)*kB != max64(int64(prefs.Alt_dl_limit), 0) {
		changes["alt_dl_limit"] = max64(int64(n), 0) * kB
	}
	if n, ok := fieldNumber(fields, "alt-speed-up"); ok && int64(n)*kB != max64(int64(prefs.Alt_up_limit), 0) {
		changes["alt_up_limit"] = max64(int64(n), 0) * kB
	}
	if len(changes) > 0 {
		log.WithField("changes", changes).Info("Setting qBittorrent speed limits")
		qBTConn.SetPreferences(changes)
	}
	if on, ok := fieldBool(fields, "alt-speed-enabled"); ok && on != qBTConn.AltSpeedEnabled() {
		qBTConn.SetAltSpeedEnabled(on)
	}

	handled := map[string]bool{"speed-limit-down": true, "speed-limit-down-enabled": true, "speed-limit-up": true,
		"speed-limit-up-enabled": true, "alt-speed-down": true, "alt-speed-up": true, "alt-speed-enabled": true}
	var unsupported []string
	var current JsonMap
	for name, raw := range fields {
		if handled[name] {
			continue
		}
		if current == nil {
			current, _ = SessionGet()
		}
		if v, ok := current[name]; !ok || !sameJSON(raw, v) {
			unsupported = append(unsupported, name)
		}
	}
	if len(unsupported) > 0 {
		sort.Strings(unsupported)
		log.Warn("session-set: not supported: ", unsupported)
		return JsonMap{}, "not supported by Reflection: " + strings.Join(unsupported, ", ")
	}
	return JsonMap{}, "success"
}

// QueueMove maps Transmission's queue moves onto qBittorrent's priorities.
// qBittorrent refuses them unless torrent queueing is on.
func QueueMove(method string, args json.RawMessage) (JsonMap, string) {
	if !qBTConn.GetPreferences().Queueing_enabled {
		return JsonMap{}, "qBittorrent's torrent queueing is turned off; turn it on in qBittorrent to change the queue order"
	}
	endpoint := map[string]string{
		"queue-move-top":    "torrents/topPrio",
		"queue-move-up":     "torrents/increasePrio",
		"queue-move-down":   "torrents/decreasePrio",
		"queue-move-bottom": "torrents/bottomPrio",
	}[method]
	qBTConn.PostWithHashes(endpoint, parseActionArgument(args))
	return JsonMap{}, "success"
}
