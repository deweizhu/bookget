package app

import (
	"bookget/config"
	"bookget/pkg/downloader"
	"bookget/pkg/gohttp"
	"bookget/pkg/util"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

type KyudbSnu struct {
	ctx    context.Context
	cancel context.CancelFunc
	client *http.Client
	jar    *cookiejar.Jar
	dm     *downloader.DownloadManager

	responseBody []byte
	tmpFile      string
	urlsFile     string
	bufBuilder   strings.Builder
	bufBody      string
	canvases     []string

	rawUrl    string
	parsedUrl *url.URL
	savePath  string
	bookId    string
}

func NewKyudbSnu() *KyudbSnu {
	ctx, cancel := context.WithCancel(context.Background())
	dm := downloader.NewDownloadManager(ctx, cancel, config.Conf.MaxConcurrent)

	// 创建自定义 Transport 忽略 SSL 验证
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}
	jar, _ := cookiejar.New(nil)
	return &KyudbSnu{
		// 初始化字段
		dm:     dm,
		client: &http.Client{Timeout: config.Conf.Timeout * time.Second, Jar: jar, Transport: tr},
		ctx:    ctx,
		cancel: cancel,
	}
}

func (r *KyudbSnu) GetRouterInit(sUrl string) (map[string]interface{}, error) {
	r.rawUrl = sUrl
	r.parsedUrl, _ = url.Parse(r.rawUrl)
	msg, err := r.Run()
	return map[string]interface{}{
		"url": r.rawUrl,
		"msg": msg,
	}, err
}

func (r *KyudbSnu) Run() (msg string, err error) {
	r.bookId = r.getBookId()
	if r.bookId == "" {
		return "[err=getBookId]", err
	}
	r.savePath = config.Conf.Directory

	r.canvases, err = r.getCanvases(r.rawUrl)
	if err != nil || r.canvases == nil {
		return "", err
	}

	r.urlsFile = path.Join(r.savePath, "urls.txt")
	err = os.WriteFile(r.urlsFile, []byte(r.bufBuilder.String()), os.ModePerm)
	if err != nil {
		return "", err
	}

	r.do(r.canvases)
	return "", nil
}

func (r *KyudbSnu) getEntryPage(sUrl string) (entry string) {
	if strings.Contains(sUrl, "book/view.do") {
		entry = "bookview"
	} else if strings.Contains(sUrl, "rendererImg.do") {
		entry = "renderer"
	}
	return entry
}

func (r *KyudbSnu) getItemId(sUrl string) (itemId string) {
	m := regexp.MustCompile(`item_cd=([A-z0-9_-]+)`).FindStringSubmatch(sUrl)
	if m != nil {
		itemId = m[1]
	}
	return itemId
}

func (r *KyudbSnu) getBookId() (bookId string) {
	m := regexp.MustCompile(`(?i)book_cd=([A-z0-9_-]+)`).FindStringSubmatch(r.rawUrl)
	if m != nil {
		bookId = m[1]
	}
	return bookId
}

func (r *KyudbSnu) do(canvases []string) (msg string, err error) {
	sizeVol := len(canvases)
	if sizeVol <= 0 {
		return "[err=letsGo]", err
	}
	fmt.Println()
	counter := 0
	for i, imgUrl := range canvases {
		if imgUrl == "" || !config.PageRange(i, sizeVol) {
			continue
		}
		ext := util.FileExt(imgUrl)
		sortId := fmt.Sprintf("%04d", i+1)
		fileName := sortId + ext
		dest := path.Join(r.savePath, fileName)
		if FileExist(dest) {
			continue
		}
		// 添加GET下载任务
		r.dm.AddTask(
			imgUrl,
			"GET",
			map[string]string{"User-Agent": config.Conf.UserAgent},
			nil,
			r.savePath,
			fileName,
			config.Conf.Threads,
		)
		counter++

	}
	fmt.Println()
	r.dm.SetBar(counter)
	r.dm.Start()
	return "", nil
}

func (r *KyudbSnu) getCanvases(vol string) (canvases []string, err error) {
	r.responseBody, err = r.getBody(r.rawUrl)
	if err != nil {
		return nil, err
	}
	htmlStr := string(r.responseBody)

	// 1) 唯一的 path 模板
	pathRe := regexp.MustCompile(`(?i)<input[^>]*name=["']path["'][^>]*value=["']([^"']+)["']`)
	pathMatch := pathRe.FindStringSubmatch(htmlStr)
	if len(pathMatch) < 2 {
		return nil, errors.New("no path input found in page")
	}
	pathTemplate := pathMatch[1] // /data01/.../GC05498_00_0001/GC05498_00_IL_0001_000a.jpg

	// 2) 提取页码区域：<ul class="tab-page-list"> ... </ul>
	pageListRe := regexp.MustCompile(`(?is)<ul[^>]*class=["'][^"']*tab-page-list[^"']*["'][^>]*>(.*?)</ul>`)
	pageListMatch := pageListRe.FindStringSubmatch(htmlStr)
	if len(pageListMatch) < 2 {
		return nil, errors.New("no tab-page-list found in page")
	}
	pageListHtml := pageListMatch[1]

	// 3) 页码（只在 tab-page-list 区域内提取）
	pageRe := regexp.MustCompile(`(?i)data-page_no=["']?([A-Za-z0-9]+)["']?`)
	pageMatches := pageRe.FindAllStringSubmatch(pageListHtml, -1)
	if len(pageMatches) == 0 {
		return nil, errors.New("no data-page_no found in tab-page-list")
	}

	// 4) 多册：<select id="vol_sel"> ... <option value="0001"> ...
	vols := []string{"0001"} // 默认单册
	volSelRe := regexp.MustCompile(`(?is)<select[^>]*id=["']vol_sel["'][^>]*>(.*?)</select>`)
	if vs := volSelRe.FindStringSubmatch(htmlStr); len(vs) > 1 {
		optRe := regexp.MustCompile(`(?i)<option[^>]*value=["']([^"']+)["']`)
		optMatches := optRe.FindAllStringSubmatch(vs[1], -1)
		if len(optMatches) > 0 {
			vols = vols[:0]
			for _, om := range optMatches {
				vols = append(vols, om[1])
			}
		}
	}

	// 5) 拆模板：目录、文件名、扩展名、文件名前缀
	baseDir := path.Dir(pathTemplate)              // /data01/.../GC05498_00_0001
	baseFile := path.Base(pathTemplate)            // GC05498_00_IL_0001_000a.jpg
	ext := path.Ext(baseFile)                      // .jpg
	nameNoExt := strings.TrimSuffix(baseFile, ext) // GC05498_00_IL_0001_000a

	// 文件名按最后一个 _ 切出页码段
	idx := strings.LastIndex(nameNoExt, "_")
	if idx < 0 {
		return nil, errors.New("cannot locate page segment in file name")
	}
	filePrefix := nameNoExt[:idx+1] // GC05498_00_IL_0001_（含册号，待替换）

	// 6) 从模板中找出当前册号（目录段末尾 4 位）
	volSegRe := regexp.MustCompile(`_(\d{4})$`)
	dirVolMatch := volSegRe.FindStringSubmatch(baseDir) // baseDir 末尾 _0001
	var tplVol string
	if len(dirVolMatch) > 1 {
		tplVol = dirVolMatch[1]
	} else {
		return nil, errors.New("cannot locate volume segment in path template")
	}

	canvases = make([]string, 0, len(vols)*len(pageMatches))
	for _, volNo := range vols {
		// 7) 替换册号：目录段 _0001 -> _volNo；文件名前缀中的 _0001 -> _volNo
		curDir := strings.TrimSuffix(baseDir, "_"+tplVol) + "_" + volNo
		curPrefix := strings.Replace(filePrefix, "_"+tplVol+"_", "_"+volNo+"_", 1)

		for _, pm := range pageMatches {
			pageNo := pm[1] // 000a / 000b ...
			newFile := curPrefix + pageNo + ext
			imgPath := curDir + "/" + newFile

			imgUrl := fmt.Sprintf(
				"%s://%s/ImageServlet.do?imgFileNm=%s&path=%s",
				r.parsedUrl.Scheme,
				r.parsedUrl.Host,
				url.QueryEscape(newFile),
				url.QueryEscape(imgPath),
			)
			canvases = append(canvases, imgUrl)
			r.bufBuilder.WriteString(imgUrl)
			r.bufBuilder.WriteString("\n")
		}
	}

	return canvases, nil
}

func (r *KyudbSnu) getBody(apiUrl string) ([]byte, error) {
	referer := url.QueryEscape(apiUrl)
	cli := gohttp.NewClient(r.ctx, gohttp.Options{
		CookieFile: config.Conf.CookieFile,
		CookieJar:  r.jar,
		Headers: map[string]interface{}{
			"User-Agent": config.Conf.UserAgent,
			"Referer":    referer,
		},
	})
	resp, err := cli.Get(apiUrl)
	if err != nil {
		return nil, err
	}
	bs, _ := resp.GetBody()
	if resp.GetStatusCode() != 200 || bs == nil {
		return nil, errors.New(fmt.Sprintf("ErrCode:%d, %s", resp.GetStatusCode(), resp.GetReasonPhrase()))
	}
	return bs, nil
}

func (r *KyudbSnu) imageDownloader(imgUrl, targetFilePath string) (ok bool, err error) {
	ctx := context.Background()
	opts := gohttp.Options{
		DestFile:    targetFilePath,
		Overwrite:   false,
		Concurrency: 1,
		CookieFile:  config.Conf.CookieFile,
		HeaderFile:  config.Conf.HeaderFile,
		CookieJar:   r.jar,
		Headers: map[string]interface{}{
			"User-Agent": config.Conf.UserAgent,
		},
	}
	res, err := gohttp.FastGet(ctx, imgUrl, opts)
	return res != nil && res.GetStatusCode() == 200, err
}
