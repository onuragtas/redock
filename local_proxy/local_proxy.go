package localproxy

import (
	"errors"
	"log"
	"net"
	docker_manager "redock/docker-manager"
	"redock/platform/database"
	"redock/platform/memory"
	"strconv"
	"sync"
	"time"

	proxy "github.com/onuragtas/reverse-proxy/proxy"
)

type StartItem struct {
	CloseSignal chan bool `json:"-"`
	Listener    net.Listener
}

type LocalProxy struct {
	startedList   map[int]StartItem
	dockerManager *docker_manager.DockerEnvironmentManager
}

// Item is the API DTO for local proxy entries.
type Item struct {
	Name       string `json:"name"`
	LocalPort  int    `json:"local_port"`
	Host       string `json:"host"`
	RemotePort int    `json:"remote_port"`
	Timeout    int    `json:"timeout"`
	Started    bool   `json:"started"`
}

// LocalProxyItem is the in-memory entity for local proxy entries.
type LocalProxyItem struct {
	memory.BaseEntity
	Name       string `json:"name"`
	LocalPort  int    `json:"local_port"`
	Host       string `json:"host"`
	RemotePort int    `json:"remote_port"`
	Timeout    int    `json:"timeout"`
	Started    bool   `json:"started"`
}

const localProxyTable = "local_proxy_items"

var localProxy *LocalProxy
var lock = sync.Mutex{}

func Init(dockerManager *docker_manager.DockerEnvironmentManager) {
	localProxy = &LocalProxy{dockerManager: dockerManager}
	localProxy.startedList = make(map[int]StartItem)
}

func GetLocalProxyManager() *LocalProxy {
	return localProxy
}

func (lp *LocalProxy) GetList() []Item {
	db := database.GetMemoryDB()
	entities := memory.FindAll[*LocalProxyItem](db, localProxyTable)
	list := make([]Item, 0, len(entities))
	for _, e := range entities {
		list = append(list, Item{
			Name:       e.Name,
			LocalPort:  e.LocalPort,
			Host:       e.Host,
			RemotePort: e.RemotePort,
			Timeout:    e.Timeout,
			Started:    e.Started,
		})
	}
	return list
}

func (lp *LocalProxy) StartAll() {
	list := lp.GetList()
	for _, item := range list {
		if !item.Started {
			lp.Start(item.LocalPort)
		}
	}
}

// StopAll tüm açık local proxy listener'ları kapatır (graceful shutdown için).
func (lp *LocalProxy) StopAll() {
	lock.Lock()
	ports := make([]int, 0, len(lp.startedList))
	for port := range lp.startedList {
		ports = append(ports, port)
	}
	lock.Unlock()
	for _, port := range ports {
		lp.Stop(port)
	}
}

func (lp *LocalProxy) Create(model Item) {
	db := database.GetMemoryDB()
	list := memory.FindAll[*LocalProxyItem](db, localProxyTable)
	for _, item := range list {
		if item.LocalPort == model.LocalPort {
			return
		}
	}
	entity := &LocalProxyItem{
		Name:       model.Name,
		LocalPort:  model.LocalPort,
		Host:       model.Host,
		RemotePort: model.RemotePort,
		Timeout:    model.Timeout,
		Started:    model.Started,
	}
	_ = memory.Create(db, localProxyTable, entity)
}

func (lp *LocalProxy) Delete(localPort int) {
	if _, ok := lp.startedList[localPort]; ok {
		lp.Stop(localPort)
	}
	db := database.GetMemoryDB()
	list := memory.FindAll[*LocalProxyItem](db, localProxyTable)
	for _, item := range list {
		if item.LocalPort == localPort {
			_ = memory.Delete[*LocalProxyItem](db, localProxyTable, item.GetID())
			return
		}
	}
}

func (lp *LocalProxy) Start(localPort int) {
	go lp.start(localPort)
}

func (lp *LocalProxy) Stop(localPort int) {
	lock.Lock()
	item, ok := lp.startedList[localPort]
	if ok {
		delete(lp.startedList, localPort)
	}
	lock.Unlock()
	if !ok {
		return
	}
	// Önce sinyali kapat, sonra listener'ı: Accept hata döndüğünde döngü
	// kapanmış kanalı görüp çıkar. Kanal kapatıldığı için Stop asla bloklanmaz.
	close(item.CloseSignal)
	item.Listener.Close()
}

func (lp *LocalProxy) start(localPort int) {
	if _, ok := lp.startedList[localPort]; ok {
		return
	}

	localProxy := lp.getProxy(localPort)
	if localProxy == nil {
		log.Println("Local proxy: no proxy configured on port", localPort)
		return
	}

	localAddr := "0.0.0.0:" + strconv.Itoa(localPort)
	listener, err := net.Listen("tcp", localAddr)
	if err != nil {
		log.Println("Local proxy listen error on", localAddr, ":", err)
		return
	}
	lock.Lock()
	closeSignal := make(chan bool)
	lp.startedList[localPort] = StartItem{Listener: listener, CloseSignal: closeSignal}
	lock.Unlock()

	log.Println("Proxy listening on", localAddr, "...")
	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-closeSignal:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Println("Local proxy accept error on", localAddr, ":", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		proxy := proxy.Proxy{
			Timeout: time.Duration(localProxy.Timeout),
			Src:     conn,
			OnResponse: func(dstRemote, dstLocal, srcRemote, srcLocal string, response []byte, srcConnection, dstConnection net.Conn) {
				// srcConnection.Write(response)
				// dstConnection.Write(response)
			},
			OnRequest: func(srcLocal, srcRemote, dstLocal, dstRemote string, request []byte, srcConnection, dstConnection net.Conn) {
				// srcConnection.Write(request)
				// dstConnection.Write(request)
			},
			RequestHost: func(request []byte, host string, src net.Conn) string {
				return host
			},
			RequestTCPDestination: func(request []byte, host string, src net.Conn) (dst net.Conn) {
				// This runs in the proxy library's goroutine: a panic here
				// would take the whole process down.
				defer func() {
					if r := recover(); r != nil {
						log.Println("Local proxy: destination lookup failed:", r)
						dst = nil
					}
				}()
				// The listener's own port says which proxy this is. (Parsing
				// LocalAddr by splitting on ":" broke on IPv6 addresses.)
				localProxy := lp.getProxy(localPort)
				if localProxy == nil {
					return nil
				}
				destination := net.JoinHostPort(localProxy.Host, strconv.Itoa(localProxy.RemotePort))
				tcp, err := net.Dial("tcp", destination)
				if err != nil {
					return nil
				}
				return tcp
			},
		}
		go func() {
			defer func() {
				if r := recover(); r != nil {
					log.Println("Local proxy: connection handler panic:", r)
					conn.Close()
				}
			}()
			proxy.Handle()
		}()
	}
}

func (lp *LocalProxy) getProxy(localPort int) *Item {
	db := database.GetMemoryDB()
	list := memory.FindAll[*LocalProxyItem](db, localProxyTable)
	for _, e := range list {
		if e.LocalPort == localPort {
			return &Item{
				Name:       e.Name,
				LocalPort:  e.LocalPort,
				Host:       e.Host,
				RemotePort: e.RemotePort,
				Timeout:    e.Timeout,
				Started:    e.Started,
			}
		}
	}
	return nil
}

func (lp *LocalProxy) GetStartedList() map[int]StartItem {
	return lp.startedList
}
