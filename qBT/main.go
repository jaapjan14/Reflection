package qBT

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/iancoleman/orderedmap"
	log "github.com/sirupsen/logrus"
	"io"
	"io/ioutil"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

func check(e error) {
	if e != nil {
		panic(e)
	}
}

func checkAndLog(e error, payload []byte) {
	if e != nil {
		tmpfile, _ := ioutil.TempFile("", "reflection")
		tmpfile.Write(payload)
		log.WithField("filename", tmpfile.Name()).Error("Saved payload in file")
		tmpfile.Close()

		panic(e)
	}
}

type Auth struct {
	LoggedIn bool
	Cookie   http.Cookie
	username string
	password string
}

type Hash string

type ID int

const (
	INVALID_ID ID = -1
)

var RECENTLY_ACTIVE_TIMEOUT = 60 * time.Second

type Connection struct {
	authMu       sync.Mutex
	addr         *url.URL
	client       *http.Client
	auth         Auth
	TorrentsList TorrentsList
}

type TorrentsList struct {
	useSync   bool
	items     map[Hash]*TorrentInfo
	activity  map[Hash]*time.Time
	deleted   map[ID]*time.Time
	rid       int
	hashIds   map[ID]Hash
	lastIndex ID
	mutex     sync.RWMutex
}

type TorrentInfoList []*TorrentInfo

func (torrents TorrentInfoList) Len() int {
	return len(torrents)
}
func (torrents TorrentInfoList) Swap(i, j int) {
	torrents[i], torrents[j] = torrents[j], torrents[i]
}

func (torrents TorrentInfoList) Less(i, j int) bool {
	return torrents[i].Id < torrents[j].Id
}

func (torrents TorrentInfoList) ConcatenateHashes() string {
	hashesStrings := make([]string, len(torrents))
	for i, torrent := range torrents {
		hashesStrings[i] = string(torrent.Hash)
	}
	return strings.Join(hashesStrings, "|")
}

func (torrents TorrentInfoList) Hashes() []Hash {
	hashesStrings := make([]Hash, len(torrents))
	for i, torrent := range torrents {
		hashesStrings[i] = torrent.Hash
	}
	return hashesStrings
}

func (list *TorrentsList) AllItems() map[Hash]*TorrentInfo {
	return list.items
}

func (list *TorrentsList) Slice() TorrentInfoList {
	list.mutex.RLock()
	defer list.mutex.RUnlock()

	result := make(TorrentInfoList, 0, len(list.items))
	for _, item := range list.items {
		result = append(result, item)
	}
	sort.Sort(result)
	return result
}

func (list *TorrentsList) GetActive() (resp TorrentInfoList) {
	list.mutex.RLock()
	defer list.mutex.RUnlock()

	for _, item := range list.items {
		activity := list.activity[item.Hash]
		if activity != nil && time.Since(*activity) < RECENTLY_ACTIVE_TIMEOUT {
			resp = append(resp, item)
		}
	}
	sort.Sort(resp)
	return
}

func (list *TorrentsList) GetRemoved() (removed []ID) {
	list.mutex.Lock() // maintainListOfDeleted below changes the map
	defer list.mutex.Unlock()

	removed = make([]ID, 0, len(list.deleted))
	for id, additionTime := range list.deleted {
		if additionTime != nil && time.Since(*additionTime) < RECENTLY_ACTIVE_TIMEOUT {
			removed = append(removed, id)
		}
	}
	list.maintainListOfDeleted(nil)
	return
}

func (list *TorrentsList) ByID(id ID) *TorrentInfo {
	list.mutex.RLock()
	defer list.mutex.RUnlock()
	if hash, ok := list.hashIds[id]; ok {
		return list.items[hash]
	} else {
		return nil
	}
}

func (list *TorrentsList) ByHash(hash Hash) *TorrentInfo {
	list.mutex.RLock()
	defer list.mutex.RUnlock()
	if item, ok := list.items[hash]; ok {
		return item
	} else {
		return nil
	}
}

func (list *TorrentsList) ItemsNum() int {
	list.mutex.RLock()
	defer list.mutex.RUnlock()
	return len(list.hashIds)
}

func (q *Connection) Init(baseUrl string, client *http.Client, useSync bool) {
	q.TorrentsList.items = make(map[Hash]*TorrentInfo, 0)
	q.TorrentsList.activity = make(map[Hash]*time.Time)
	q.TorrentsList.deleted = make(map[ID]*time.Time)
	q.TorrentsList.hashIds = make(map[ID]Hash)
	q.TorrentsList.useSync = useSync
	q.TorrentsList.rid = 0
	q.authMu.Lock()
	q.auth = Auth{}
	q.authMu.Unlock()

	apiAddr, _ := url.Parse("api/v2/")
	parsedBaseAddr, _ := url.Parse(baseUrl)
	q.addr = parsedBaseAddr.ResolveReference(apiAddr)
	q.client = client
}

func (q *Connection) IsLoggedIn() bool {
	q.authMu.Lock()
	defer q.authMu.Unlock()
	return q.auth.LoggedIn
}

func (q *Connection) MakeRequestURLWithParam(path string, params map[string]string) string {
	if strings.HasPrefix(path, "/") {
		panic("Invalid API path: " + path)
	}
	parsedPath, err := url.Parse(path)
	check(err)
	u := q.addr.ResolveReference(parsedPath)
	if len(params) > 0 {
		query := u.Query()
		for key, value := range params {
			query.Set(key, value)
		}
		u.RawQuery = query.Encode()
	}

	return u.String()
}

func (q *Connection) MakeRequestURL(path string) string {
	return q.MakeRequestURLWithParam(path, map[string]string{})
}

func (q *Connection) UpdateTorrentListDirectly() TorrentInfoList {
	torrents := make(TorrentInfoList, 0)

	params := map[string]string{}
	url := q.MakeRequestURLWithParam("torrents/info", params)
	torrentsJSON := q.DoGET(url)

	err := json.Unmarshal(torrentsJSON, &torrents)
	checkAndLog(err, torrentsJSON)

	q.TorrentsList.items = make(map[Hash]*TorrentInfo)
	for _, torrent := range torrents {
		q.TorrentsList.items[torrent.Hash] = torrent
		torrent.Id = INVALID_ID
	}
	return torrents
}

func (q *Connection) UpdateCachedTorrentsList() (added, deleted TorrentInfoList) {
	torrentsList := &q.TorrentsList
	url := q.MakeRequestURLWithParam("sync/maindata", map[string]string{"rid": strconv.Itoa(torrentsList.rid)})
	mainData := q.DoGET(url)

	mainDataCache := MainData{}

	err := json.Unmarshal(mainData, &mainDataCache)
	checkAndLog(err, mainData)

	torrentsList.rid = mainDataCache.Rid
	now := time.Now()
	remove := func(hash Hash) {
		if torrent, exists := torrentsList.items[hash]; exists {
			deleted = append(deleted, torrent)
			delete(torrentsList.items, hash)
			delete(torrentsList.activity, hash)
		}
	}
	for _, deletedHash := range mainDataCache.Torrents_removed {
		remove(deletedHash)
	}
	if mainDataCache.Full_update && mainDataCache.Torrents == nil {
		// A full list without torrents: qBittorrent has none.
		for hash := range torrentsList.items {
			remove(hash)
		}
	}

	if mainDataCache.Torrents != nil {
		orderedTorrentsMap := orderedmap.New()

		err = json.Unmarshal(*mainDataCache.Torrents, &orderedTorrentsMap)
		checkAndLog(err, *mainDataCache.Torrents)

		nativeTorrentsMap := make(map[Hash]*json.RawMessage)

		err = json.Unmarshal(*mainDataCache.Torrents, &nativeTorrentsMap)
		checkAndLog(err, *mainDataCache.Torrents)

		if mainDataCache.Full_update {
			// A full list replaces what we knew (new session, qBittorrent
			// restart). It has no torrents_removed, so anything missing from
			// it was removed in the meantime.
			for hash := range torrentsList.items {
				if _, exists := nativeTorrentsMap[hash]; !exists {
					remove(hash)
				}
			}
		}

		for _, hashString := range orderedTorrentsMap.Keys() {
			hash := Hash(hashString)
			torrent, exists := torrentsList.items[hash]
			if !exists {
				torrent = &TorrentInfo{Id: INVALID_ID}
				torrentsList.items[hash] = torrent
				added = append(added, torrent)
			}
			err := json.Unmarshal(*nativeTorrentsMap[hash], torrent)
			checkAndLog(err, mainData)
			torrent.Hash = hash
			torrentsList.activity[hash] = &now
		}
	}

	return
}

func (q *Connection) UpdateTorrentsList() {
	q.TorrentsList.mutex.Lock()
	defer q.TorrentsList.mutex.Unlock()

	if q.TorrentsList.useSync {
		added, deleted := q.UpdateCachedTorrentsList()
		q.TorrentsList.DeleteIDsSync(deleted)
		q.TorrentsList.UpdateIDs(added)
	} else {
		added := q.UpdateTorrentListDirectly()
		q.TorrentsList.DeleteIDsFullRescan()
		q.TorrentsList.UpdateIDs(added)
	}
}

// Categories returns the names of the categories defined in qBittorrent.
func (q *Connection) Categories() []string {
	var cats map[string]json.RawMessage
	data := q.DoGET(q.MakeRequestURL("torrents/categories"))
	check(json.Unmarshal(data, &cats))
	names := make([]string, 0, len(cats))
	for name := range cats {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// SetCategory sets (or with "" clears) the category of the given torrents.
func (q *Connection) SetCategory(torrents TorrentInfoList, category string) {
	q.PostForm(q.MakeRequestURL("torrents/setCategory"),
		url.Values{"hashes": {torrents.ConcatenateHashes()}, "category": {category}})
}

// ReplaceTags removes all tags from the given torrents, then adds tags.
func (q *Connection) ReplaceTags(torrents TorrentInfoList, tags []string) {
	hashes := torrents.ConcatenateHashes()
	q.PostForm(q.MakeRequestURL("torrents/removeTags"), url.Values{"hashes": {hashes}})
	if len(tags) > 0 {
		q.PostForm(q.MakeRequestURL("torrents/addTags"),
			url.Values{"hashes": {hashes}, "tags": {strings.Join(tags, ",")}})
	}
}

// SetPreferences changes qBittorrent preferences (only the keys given).
func (q *Connection) SetPreferences(prefs map[string]interface{}) {
	data, err := json.Marshal(prefs)
	check(err)
	q.PostForm(q.MakeRequestURL("app/setPreferences"), url.Values{"json": {string(data)}})
}

// AltSpeedEnabled reports whether qBittorrent's alternative speed limits are on.
func (q *Connection) AltSpeedEnabled() bool {
	return strings.TrimSpace(string(q.DoGET(q.MakeRequestURL("transfer/speedLimitsMode")))) == "1"
}

func (q *Connection) SetAltSpeedEnabled(on bool) {
	mode := "0"
	if on {
		mode = "1"
	}
	q.PostForm(q.MakeRequestURL("transfer/setSpeedLimitsMode"), url.Values{"mode": {mode}})
}

// SetTorrentSpeedLimit sets a per-torrent limit in bytes/s (0 = unlimited).
// direction is "Upload" or "Download".
func (q *Connection) SetTorrentSpeedLimit(torrents TorrentInfoList, direction string, bytesPerSec int64) {
	q.PostForm(q.MakeRequestURL("torrents/set"+direction+"Limit"),
		url.Values{"hashes": {torrents.ConcatenateHashes()}, "limit": {strconv.FormatInt(bytesPerSec, 10)}})
}

// ShareLimits is the set qBittorrent's setShareLimits needs, all at once.
type ShareLimits struct {
	Ratio           float64
	SeedingMinutes  int
	InactiveMinutes int
	Mode, Action    string
}

func (q *Connection) SetShareLimits(torrents TorrentInfoList, l ShareLimits) {
	q.PostForm(q.MakeRequestURL("torrents/setShareLimits"), url.Values{
		"hashes":                   {torrents.ConcatenateHashes()},
		"ratioLimit":               {strconv.FormatFloat(l.Ratio, 'f', -1, 64)},
		"seedingTimeLimit":         {strconv.Itoa(l.SeedingMinutes)},
		"inactiveSeedingTimeLimit": {strconv.Itoa(l.InactiveMinutes)},
		"shareLimitsMode":          {l.Mode},
		"shareLimitAction":         {l.Action},
	})
}

// FreshTorrentInfo fetches the given torrents straight from qBittorrent and
// checks that the limit fields are present, so callers never mistake a missing
// value for 0 (a seeding-time limit of 0 would stop a torrent at once).
func (q *Connection) FreshTorrentInfo(torrents TorrentInfoList) TorrentInfoList {
	params := map[string]string{"hashes": torrents.ConcatenateHashes()}
	if len(torrents) > 100 { // keep the URL short: fetch everything, filter below
		params = map[string]string{}
	}
	data := q.DoGET(q.MakeRequestURLWithParam("torrents/info", params))
	var raw []map[string]json.RawMessage
	check(json.Unmarshal(data, &raw))
	for _, item := range raw {
		for _, key := range []string{"up_limit", "dl_limit", "ratio_limit", "seeding_time_limit", "inactive_seeding_time_limit"} {
			if _, ok := item[key]; !ok {
				panic("qBittorrent did not report " + key + "; not changing limits")
			}
		}
	}
	var all TorrentInfoList
	check(json.Unmarshal(data, &all))
	wanted := map[Hash]bool{}
	for _, t := range torrents {
		wanted[t.Hash] = true
	}
	var fresh TorrentInfoList
	for _, t := range all {
		if wanted[t.Hash] {
			fresh = append(fresh, t)
		}
	}
	if len(fresh) != len(torrents) {
		panic(fmt.Sprintf("asked qBittorrent for %d torrents, got %d; not changing limits", len(torrents), len(fresh)))
	}
	return fresh
}

func (q *Connection) AddNewCategory(category string) {
	// qBT 5.x requires POST for createCategory
	q.PostForm(q.MakeRequestURL("torrents/createCategory"), url.Values{"category": {category}})
}

func (q *Connection) GetPropsGeneral(hash Hash) (propGeneral PropertiesGeneral) {
	propGeneralURL := q.MakeRequestURLWithParam("torrents/properties", map[string]string{"hash": string(hash)})
	propGeneralRaw := q.DoGET(propGeneralURL)

	// Ignore parse errors - qBittorrent 5.x may have new fields
	json.Unmarshal(propGeneralRaw, &propGeneral)
	return
}

func (q *Connection) GetPropsTrackers(hash Hash) (trackers []PropertiesTrackers) {
	trackersURL := q.MakeRequestURLWithParam("torrents/trackers", map[string]string{"hash": string(hash)})
	trackersRaw := q.DoGET(trackersURL)

	// Ignore parse errors - qBittorrent 5.x may have new fields
	json.Unmarshal(trackersRaw, &trackers)
	return
}

func (q *Connection) GetPiecesStates(hash Hash) (pieces []byte) {
	piecesURL := q.MakeRequestURLWithParam("torrents/pieceStates", map[string]string{"hash": string(hash)})
	piecesRaw := q.DoGET(piecesURL)

	// Ignore parse errors
	json.Unmarshal(piecesRaw, &pieces)
	return
}

func (q *Connection) GetPreferences() (pref Preferences) {
	prefURL := q.MakeRequestURL("app/preferences")
	prefRaw := q.DoGET(prefURL)

	// Ignore parse errors - qBittorrent 5.x has new fields
	json.Unmarshal(prefRaw, &pref)
	return
}

func (q *Connection) GetTransferInfo() (info TransferInfo) {
	infoURL := q.MakeRequestURL("transfer/info")
	infoRaw := q.DoGET(infoURL)

	// Ignore parse errors - qBittorrent 5.x may have new fields
	json.Unmarshal(infoRaw, &info)
	return
}

func (q *Connection) GetVersion() string {
	versionURL := q.MakeRequestURL("app/version")
	return string(q.DoGET(versionURL))
}

func (q *Connection) GetPropsFiles(hash Hash) (files []PropertiesFiles) {
	filesURL := q.MakeRequestURLWithParam("torrents/files", map[string]string{"hash": string(hash)})
	filesRaw := q.DoGET(filesURL)

	// Ignore parse errors - qBittorrent 5.x may have new fields
	json.Unmarshal(filesRaw, &files)
	return
}

func (q *Connection) DoGET(url string) []byte {
	return q.doRequest("GET", url, "", nil)
}

func (q *Connection) DoPOST(url string, contentType string, body io.Reader) []byte {
	var payload []byte
	if body != nil {
		var err error
		payload, err = ioutil.ReadAll(body)
		check(err)
	}
	return q.doRequest("POST", url, contentType, payload)
}

// doRequest sends one request to qBittorrent. If qBittorrent answers 403
// (session expired) and we logged in before, it logs in again with the same
// credentials and retries once. Transport errors and timeouts panic; the RPC
// handler turns that into an error reply for the client.
func (q *Connection) doRequest(method, url, contentType string, payload []byte) []byte {
	status, data := q.send(method, url, contentType, payload)
	if status == http.StatusForbidden && q.relogin() {
		status, data = q.send(method, url, contentType, payload)
	}
	if status == http.StatusForbidden {
		panic(fmt.Sprintf("qBittorrent refused %s %s: 403 Forbidden (session expired or not allowed)", method, url))
	}
	return data
}

func (q *Connection) send(method, url, contentType string, payload []byte) (int, []byte) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, url, body)
	check(err)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cookie := q.currentCookie(); cookie.Name != "" {
		req.AddCookie(&cookie)
	}

	resp, err := q.client.Do(req)
	check(err)
	defer resp.Body.Close()
	data, err := ioutil.ReadAll(resp.Body)
	check(err)
	q.adoptSessionCookie(resp.Cookies())
	return resp.StatusCode, data
}

// adoptSessionCookie switches to the session cookie of a normal response.
// Sessions end after an idle timeout, and qBittorrent 5.3 also drops the least
// recently used one when there are too many (15 by default). If our address is
// in its auth bypass whitelist, qBittorrent then does not answer 403: it
// silently starts a new session.
// Without its cookie every request would get yet another new session, and
// sync/maindata would send the full list each time.
func (q *Connection) adoptSessionCookie(cookies []*http.Cookie) {
	sid := sessionCookie(cookies)
	if sid.Name == "" || sid.Value == "" || sid.MaxAge < 0 {
		return
	}
	q.authMu.Lock()
	defer q.authMu.Unlock()
	if q.auth.LoggedIn {
		q.auth.Cookie = sid
	}
}

// sessionCookie returns the first cookie whose name contains SID, if any.
func sessionCookie(cookies []*http.Cookie) http.Cookie {
	for _, c := range cookies {
		if c != nil && strings.Contains(strings.ToUpper(c.Name), "SID") {
			return *c
		}
	}
	return http.Cookie{}
}

func (q *Connection) currentCookie() http.Cookie {
	q.authMu.Lock()
	defer q.authMu.Unlock()
	return q.auth.Cookie
}

// relogin repeats the last successful login. It returns false if we never
// logged in, or if logging in again fails (then the client is asked to log in).
func (q *Connection) relogin() bool {
	q.authMu.Lock()
	had, user, pass := q.auth.LoggedIn, q.auth.username, q.auth.password
	q.auth.LoggedIn = false
	q.authMu.Unlock()
	if !had {
		return false
	}
	log.Info("qBittorrent session expired, logging in again")
	return q.Login(user, pass)
}

func (q *Connection) PostForm(url string, data url.Values) []byte {
	return q.DoPOST(url, "application/x-www-form-urlencoded", strings.NewReader(data.Encode()))
}

func (q *Connection) Login(username, password string) bool {
	resp, err := q.client.PostForm(q.MakeRequestURL("auth/login"),
		url.Values{"username": {username}, "password": {password}})
	check(err)
	defer resp.Body.Close()
	body, _ := ioutil.ReadAll(resp.Body)
	ok, cookie := loginResult(resp.StatusCode, body, resp.Cookies())

	q.authMu.Lock()
	defer q.authMu.Unlock()
	q.auth.LoggedIn, q.auth.Cookie = ok, cookie
	if ok {
		q.auth.username, q.auth.password = username, password
	}
	return ok
}

// loginResult decides whether an auth/login response means success.
// qBittorrent up to 5.2 answers 200 "Ok." with a cookie named SID.
// qBittorrent 5.3 can answer 204 with no body, and with no cookie at all when
// the client's address is in the auth bypass whitelist. The cookie name may
// also differ (e.g. QBT_SID_<port>), so take any cookie whose name contains SID.
func loginResult(status int, body []byte, cookies []*http.Cookie) (bool, http.Cookie) {
	sid := sessionCookie(cookies)
	text := strings.TrimSpace(string(body))
	switch {
	case status == http.StatusNoContent:
		return true, sid
	case status == http.StatusOK && text == "Fails.":
		return false, http.Cookie{}
	case status == http.StatusOK && (text == "Ok." || sid.Name != ""):
		return true, sid
	}
	return false, http.Cookie{}
}

func (q *Connection) PostWithHashes(path string, torrents TorrentInfoList) {
	hashes := torrents.ConcatenateHashes()
	q.PostForm(q.MakeRequestURL(path), url.Values{"hashes": {hashes}})
}

func (q *Connection) SetToggleFlag(path string, hash Hash, newState bool) {
	item := q.TorrentsList.ByHash(hash)
	if item.Seq_dl != newState {
		q.PostForm(q.MakeRequestURL(path),
			url.Values{"hashes": {string(hash)}})
	}
	return
}

func (q *Connection) SetSequentialDownload(hash Hash, newState bool) {
	q.SetToggleFlag("torrents/toggleSequentialDownload", hash, newState)
}

func (q *Connection) SetFirstLastPieceFirst(hash Hash, newState bool) {
	q.SetToggleFlag("torrents/toggleFirstLastPiecePrio", hash, newState)
}

func (list *TorrentsList) DeleteIDsSync(deleted TorrentInfoList) {
	for _, torrent := range deleted {
		if _, exists := list.hashIds[torrent.Id]; exists {
			log.WithField("hash", torrent.Hash).WithField("id", torrent.Id).Info("Hash was removed from the torrent list")
			delete(list.hashIds, torrent.Id)
			list.maintainListOfDeleted(torrent)
		}
	}
}

func (list *TorrentsList) DeleteIDsFullRescan() {
	for id, hash := range list.hashIds {
		if torrent, exists := list.items[hash]; exists {
			torrent.Id = id
		} else {
			log.WithField("hash", hash).WithField("id", id).Info("Hash disappeared from the torrent list")
			delete(list.hashIds, id)
			list.maintainListOfDeleted(torrent)
		}
	}
}

func (list *TorrentsList) maintainListOfDeleted(deletedTorrent *TorrentInfo) {
	for id, additionTime := range list.deleted {
		if additionTime != nil && time.Since(*additionTime) > RECENTLY_ACTIVE_TIMEOUT {
			delete(list.deleted, id)
		}
	}

	if deletedTorrent != nil {
		now := time.Now()
		list.deleted[deletedTorrent.Id] = &now
	}
}

func (list *TorrentsList) UpdateIDs(added TorrentInfoList) {
	for _, torrent := range added {
		if torrent.Id == INVALID_ID {
			list.hashIds[list.lastIndex] = torrent.Hash
			torrent.Id = list.lastIndex
			log.WithField("hash", torrent.Hash).WithField("id", list.lastIndex).Info("Torrent got assigned ID")
			list.lastIndex++
		}
	}
}
