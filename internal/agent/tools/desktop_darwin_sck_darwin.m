//go:build darwin && cgo

#import <Foundation/Foundation.h>
#import <CoreGraphics/CoreGraphics.h>
#import <CoreMedia/CoreMedia.h>
#import <CoreVideo/CoreVideo.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>
#include <pthread.h>
#include <stdlib.h>
#include <string.h>
#include "desktop_darwin_sck_darwin.h"

#if __has_feature(objc_arc)
#define RAT_BRIDGE(T, x) ((__bridge T)(x))
#define RAT_RELEASE(x) ((void)(x))
#define RAT_RETAIN(x) (x)
#define RAT_DEALLOC_SUPER() ((void)0)
#else
#define RAT_BRIDGE(T, x) ((T)(x))
#define RAT_RELEASE(x) do { if ((x) != nil) { [(x) release]; } } while (0)
#define RAT_RETAIN(x) [(x) retain]
#define RAT_DEALLOC_SUPER() [super dealloc]
#endif

// RATSCKWaitState 托管异步 completionHandler 与同步等待方之间的共享结果，
// 通过标准引用计数确保超时返回后延迟回调仍可安全执行而无 UAF 或数据竞争。
API_AVAILABLE(macos(12.3))
@interface RATSCKWaitState : NSObject {
    pthread_mutex_t _lock;
    BOOL _timedOut;
    BOOL _started;
    SCDisplay *_display;
    dispatch_semaphore_t _sem;
}
- (void)finishWithDisplay:(SCDisplay * _Nullable)disp;
- (void)finishStarted:(BOOL)ok;
- (void)signalOnly;
- (BOOL)waitMillis:(int64_t)ms outDisplay:(SCDisplay * _Nullable * _Nullable)outDisp outStarted:(BOOL * _Nullable)outStarted;
@end

@implementation RATSCKWaitState

- (instancetype)init {
    self = [super init];
    if (self) {
        pthread_mutex_init(&_lock, NULL);
        _sem = dispatch_semaphore_create(0);
    }
    return self;
}

- (void)dealloc {
    pthread_mutex_lock(&_lock);
    SCDisplay *d = _display;
    _display = nil;
    pthread_mutex_unlock(&_lock);
    RAT_RELEASE(d);
    pthread_mutex_destroy(&_lock);
    RAT_RELEASE(_sem);
    RAT_DEALLOC_SUPER();
}

- (void)finishWithDisplay:(SCDisplay * _Nullable)disp {
    pthread_mutex_lock(&_lock);
    if (!_timedOut && disp != nil) {
        _display = RAT_RETAIN(disp);
    }
    pthread_mutex_unlock(&_lock);
    dispatch_semaphore_signal(_sem);
}

- (void)finishStarted:(BOOL)ok {
    pthread_mutex_lock(&_lock);
    if (!_timedOut) {
        _started = ok;
    }
    pthread_mutex_unlock(&_lock);
    dispatch_semaphore_signal(_sem);
}

- (void)signalOnly {
    dispatch_semaphore_signal(_sem);
}

- (BOOL)waitMillis:(int64_t)ms outDisplay:(SCDisplay * _Nullable * _Nullable)outDisp outStarted:(BOOL * _Nullable)outStarted {
    long rc = dispatch_semaphore_wait(_sem, dispatch_time(DISPATCH_TIME_NOW, ms * NSEC_PER_MSEC));
    pthread_mutex_lock(&_lock);
    BOOL ok = (rc == 0);
    if (!ok) {
        _timedOut = YES;
    }
    if (outDisp != NULL) {
        *outDisp = ok ? RAT_RETAIN(_display) : nil;
    }
    if (outStarted != NULL) {
        *outStarted = ok ? _started : NO;
    }
    pthread_mutex_unlock(&_lock);
    return ok;
}

@end

API_AVAILABLE(macos(12.3))
@interface RATSCKSession : NSObject <SCStreamOutput, SCStreamDelegate> {
    pthread_mutex_t _lock;
    uint8_t *_frameBuf;
    size_t _frameCap;
    int _w;
    int _h;
    int _stride;
    BOOL _hasFrame;
    BOOL _broken;
    dispatch_semaphore_t _firstFrameSem;
    BOOL _signaledFirst;
}
@property (nonatomic, assign) CGDirectDisplayID displayID;
@property (nonatomic, strong) SCStream *stream;
@property (nonatomic, strong) dispatch_queue_t queue;
@end

@implementation RATSCKSession

- (instancetype)initWithDisplayID:(CGDirectDisplayID)did {
    self = [super init];
    if (self) {
        _displayID = did;
        pthread_mutex_init(&_lock, NULL);
        _firstFrameSem = dispatch_semaphore_create(0);
        NSString *qName = [NSString stringWithFormat:@"com.remoteassist.sck.%u", (unsigned int)did];
        _queue = dispatch_queue_create([qName UTF8String], DISPATCH_QUEUE_SERIAL);
    }
    return self;
}

- (void)dealloc {
    pthread_mutex_lock(&_lock);
    if (_frameBuf != NULL) {
        free(_frameBuf);
        _frameBuf = NULL;
        _frameCap = 0;
    }
    pthread_mutex_unlock(&_lock);
    pthread_mutex_destroy(&_lock);
    RAT_RELEASE(_stream);
    RAT_RELEASE(_queue);
    RAT_RELEASE(_firstFrameSem);
    RAT_DEALLOC_SUPER();
}

- (BOOL)isBroken {
    pthread_mutex_lock(&_lock);
    BOOL b = _broken;
    pthread_mutex_unlock(&_lock);
    return b;
}

- (void)stream:(SCStream *)stream didStopWithError:(NSError *)error {
    (void)stream;
    (void)error;
    pthread_mutex_lock(&_lock);
    _broken = YES;
    if (!_signaledFirst) {
        _signaledFirst = YES;
        dispatch_semaphore_signal(_firstFrameSem);
    }
    pthread_mutex_unlock(&_lock);
}

- (void)stream:(SCStream *)stream
didOutputSampleBuffer:(CMSampleBufferRef)sampleBuffer
        ofType:(SCStreamOutputType)type {
    (void)stream;
    if (type != SCStreamOutputTypeScreen || sampleBuffer == NULL || !CMSampleBufferIsValid(sampleBuffer)) {
        return;
    }
    CFArrayRef attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, false);
    if (attachments != NULL && CFArrayGetCount(attachments) > 0) {
        CFDictionaryRef dict = (CFDictionaryRef)CFArrayGetValueAtIndex(attachments, 0);
        if (dict != NULL) {
            NSNumber *status = RAT_BRIDGE(NSNumber *, CFDictionaryGetValue(dict, RAT_BRIDGE(const void *, SCStreamFrameInfoStatus)));
            if (status != nil && status.integerValue != SCFrameStatusComplete) {
                return;
            }
        }
    }
    CVImageBufferRef imgBuf = CMSampleBufferGetImageBuffer(sampleBuffer);
    if (imgBuf == NULL) {
        return;
    }
    CVPixelBufferRef pb = (CVPixelBufferRef)imgBuf;
    if (CVPixelBufferLockBaseAddress(pb, kCVPixelBufferLock_ReadOnly) != kCVReturnSuccess) {
        return;
    }
    void *base = CVPixelBufferGetBaseAddress(pb);
    size_t w = CVPixelBufferGetWidth(pb);
    size_t h = CVPixelBufferGetHeight(pb);
    size_t bpr = CVPixelBufferGetBytesPerRow(pb);
    if (base != NULL && w > 0 && h > 0 && bpr >= w * 4) {
        size_t need = bpr * h;
        pthread_mutex_lock(&_lock);
        if (_frameCap < need) {
            uint8_t *nb = (uint8_t *)realloc(_frameBuf, need);
            if (nb != NULL) {
                _frameBuf = nb;
                _frameCap = need;
            }
        }
        if (_frameBuf != NULL && _frameCap >= need) {
            memcpy(_frameBuf, base, need);
            _w = (int)w;
            _h = (int)h;
            _stride = (int)bpr;
            _hasFrame = YES;
            if (!_signaledFirst) {
                _signaledFirst = YES;
                dispatch_semaphore_signal(_firstFrameSem);
            }
        }
        pthread_mutex_unlock(&_lock);
    }
    CVPixelBufferUnlockBaseAddress(pb, kCVPixelBufferLock_ReadOnly);
}

- (int)copyLatestFrameW:(int *)outW H:(int *)outH stride:(int *)outStride buf:(void **)outBuf {
    pthread_mutex_lock(&_lock);
    BOOL ready = _hasFrame;
    BOOL broken = _broken;
    pthread_mutex_unlock(&_lock);

    if (!ready && !broken) {
        dispatch_semaphore_wait(_firstFrameSem, dispatch_time(DISPATCH_TIME_NOW, (int64_t)(300 * NSEC_PER_MSEC)));
    }

    pthread_mutex_lock(&_lock);
    if (!_hasFrame || _broken || _frameBuf == NULL || _w <= 0 || _h <= 0 || _stride < _w * 4) {
        pthread_mutex_unlock(&_lock);
        return 0;
    }
    size_t sz = (size_t)_stride * (size_t)_h;
    void *cp = malloc(sz);
    if (cp == NULL) {
        pthread_mutex_unlock(&_lock);
        return 0;
    }
    memcpy(cp, _frameBuf, sz);
    *outW = _w;
    *outH = _h;
    *outStride = _stride;
    *outBuf = cp;
    pthread_mutex_unlock(&_lock);
    return 1;
}

- (void)stopSync {
    pthread_mutex_lock(&_lock);
    SCStream *s = RAT_RETAIN(self.stream);
    self.stream = nil;
    pthread_mutex_unlock(&_lock);
    if (s != nil) {
        [s removeStreamOutput:self type:SCStreamOutputTypeScreen error:nil];
        RATSCKWaitState *ws = [[RATSCKWaitState alloc] init];
        [s stopCaptureWithCompletionHandler:^(NSError * _Nullable err) {
            (void)err;
            [ws signalOnly];
        }];
        [ws waitMillis:500 outDisplay:NULL outStarted:NULL];
        RAT_RELEASE(ws);
        RAT_RELEASE(s);
    }
}

@end

static pthread_mutex_t g_sck_mu = PTHREAD_MUTEX_INITIALIZER;
static NSMutableDictionary<NSNumber *, id> *g_sck_sessions = nil;

// 返回 +1 拥有的 RATSCKSession（调用方负责 RAT_RELEASE）。
API_AVAILABLE(macos(12.3))
static RATSCKSession *rat_sck_create_session(CGDirectDisplayID displayID) {
    RATSCKWaitState *contentWS = [[RATSCKWaitState alloc] init];
    [SCShareableContent getShareableContentExcludingDesktopWindows:NO
                                               onScreenWindowsOnly:YES
                                                 completionHandler:^(SCShareableContent * _Nullable content, NSError * _Nullable error) {
        SCDisplay *found = nil;
        if (error == nil && content != nil) {
            for (SCDisplay *d in content.displays) {
                if (d.displayID == displayID) {
                    found = d;
                    break;
                }
            }
        }
        [contentWS finishWithDisplay:found];
    }];
    SCDisplay *target = nil;
    BOOL okWait = [contentWS waitMillis:2000 outDisplay:&target outStarted:NULL];
    RAT_RELEASE(contentWS);
    if (!okWait || target == nil) {
        RAT_RELEASE(target);
        return nil;
    }

    SCStreamConfiguration *cfg = [[SCStreamConfiguration alloc] init];
    // SCDisplay.width/height 是逻辑点，SCStreamConfiguration 需要物理像素，
    // 在 2x Retina 屏上直接传逻辑点会把清晰度降到 1/4。优先用 CGDisplayMode 的物理像素尺寸。
    size_t pixW = (size_t)target.width;
    size_t pixH = (size_t)target.height;
    CGDisplayModeRef mode = CGDisplayCopyDisplayMode(displayID);
    if (mode != NULL) {
        size_t mw = CGDisplayModeGetPixelWidth(mode);
        size_t mh = CGDisplayModeGetPixelHeight(mode);
        if (mw > 0 && mh > 0) {
            pixW = mw;
            pixH = mh;
        }
        CGDisplayModeRelease(mode);
    }
    cfg.width = pixW;
    cfg.height = pixH;
    cfg.pixelFormat = kCVPixelFormatType_32BGRA;
    cfg.showsCursor = YES;
    cfg.minimumFrameInterval = CMTimeMake(1, 30);
    cfg.queueDepth = 3;

    SCContentFilter *filter = [[SCContentFilter alloc] initWithDisplay:target excludingWindows:@[]];
    RAT_RELEASE(target);
    RATSCKSession *sess = [[RATSCKSession alloc] initWithDisplayID:displayID];
    SCStream *stream = [[SCStream alloc] initWithFilter:filter configuration:cfg delegate:sess];
    RAT_RELEASE(filter);
    RAT_RELEASE(cfg);
    NSError *addErr = nil;
    if (![stream addStreamOutput:sess type:SCStreamOutputTypeScreen sampleHandlerQueue:sess.queue error:&addErr]) {
        RAT_RELEASE(stream);
        RAT_RELEASE(sess);
        return nil;
    }
    sess.stream = stream;
    RAT_RELEASE(stream);

    RATSCKWaitState *startWS = [[RATSCKWaitState alloc] init];
    [sess.stream startCaptureWithCompletionHandler:^(NSError * _Nullable error) {
        [startWS finishStarted:(error == nil)];
    }];
    BOOL started = NO;
    BOOL startWaitOK = [startWS waitMillis:2000 outDisplay:NULL outStarted:&started];
    RAT_RELEASE(startWS);
    if (!startWaitOK || !started) {
        [sess stopSync];
        RAT_RELEASE(sess);
        return nil;
    }
    return sess;
}

int rat_sck_grab(uint32_t displayID, int *outW, int *outH, int *outStride, void **outBuf) {
    @autoreleasepool {
        if (@available(macOS 12.3, *)) {
            if (outW == NULL || outH == NULL || outStride == NULL || outBuf == NULL) {
                return 0;
            }
            NSNumber *key = @(displayID);
            RATSCKSession *sess = nil;

            pthread_mutex_lock(&g_sck_mu);
            if (g_sck_sessions == nil) {
                g_sck_sessions = [[NSMutableDictionary alloc] init];
            }
            RATSCKSession *cached = (RATSCKSession *)g_sck_sessions[key];
            if (cached != nil && [cached isBroken]) {
                RATSCKSession *old = RAT_RETAIN(cached);
                [g_sck_sessions removeObjectForKey:key];
                pthread_mutex_unlock(&g_sck_mu);
                [old stopSync];
                RAT_RELEASE(old);
            } else {
                sess = RAT_RETAIN(cached);
                pthread_mutex_unlock(&g_sck_mu);
            }

            if (sess == nil) {
                RATSCKSession *created = rat_sck_create_session((CGDirectDisplayID)displayID);
                if (created == nil) {
                    return 0;
                }
                pthread_mutex_lock(&g_sck_mu);
                RATSCKSession *existing = (RATSCKSession *)g_sck_sessions[key];
                if (existing != nil && ![existing isBroken]) {
                    sess = RAT_RETAIN(existing);
                    pthread_mutex_unlock(&g_sck_mu);
                    [created stopSync];
                    RAT_RELEASE(created);
                } else {
                    // 并发重建期间字典中若已存在刚变为 broken 的旧会话，必须显式 stopSync 破除
                    // sess <-> SCStream 强引用循环，避免直接覆盖字典导致原生缓冲永久泄漏。
                    RATSCKSession *replaced = (existing != nil) ? RAT_RETAIN(existing) : nil;
                    g_sck_sessions[key] = created;
                    sess = created; // 接管 +1 所有权
                    pthread_mutex_unlock(&g_sck_mu);
                    if (replaced != nil) {
                        [replaced stopSync];
                        RAT_RELEASE(replaced);
                    }
                }
            }
            int ok = [sess copyLatestFrameW:outW H:outH stride:outStride buf:outBuf];
            RAT_RELEASE(sess);
            return ok;
        }
        return 0;
    }
}

void rat_sck_release_all(void) {
    @autoreleasepool {
        if (@available(macOS 12.3, *)) {
            NSArray *all = nil;
            pthread_mutex_lock(&g_sck_mu);
            if (g_sck_sessions != nil && g_sck_sessions.count > 0) {
                all = [[g_sck_sessions allValues] copy];
                [g_sck_sessions removeAllObjects];
            }
            pthread_mutex_unlock(&g_sck_mu);
            for (RATSCKSession *s in all) {
                [s stopSync];
            }
            RAT_RELEASE(all);
        }
    }
}
