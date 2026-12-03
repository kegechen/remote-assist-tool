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
    SCStream *s = RAT_RETAIN(self.stream);
    self.stream = nil;
    if (s != nil) {
        dispatch_semaphore_t sem = dispatch_semaphore_create(0);
        [s stopCaptureWithCompletionHandler:^(NSError * _Nullable err) {
            (void)err;
            dispatch_semaphore_signal(sem);
        }];
        dispatch_semaphore_wait(sem, dispatch_time(DISPATCH_TIME_NOW, (int64_t)(500 * NSEC_PER_MSEC)));
        RAT_RELEASE(sem);
        RAT_RELEASE(s);
    }
}

@end

static pthread_mutex_t g_sck_mu = PTHREAD_MUTEX_INITIALIZER;
static NSMutableDictionary<NSNumber *, id> *g_sck_sessions = nil;

// 返回 +1 拥有的 RATSCKSession（调用方负责 RAT_RELEASE）。
API_AVAILABLE(macos(12.3))
static RATSCKSession *rat_sck_create_session(CGDirectDisplayID displayID) {
    __block SCDisplay *target = nil;
    dispatch_semaphore_t sem = dispatch_semaphore_create(0);
    [SCShareableContent getShareableContentExcludingDesktopWindows:NO
                                               onScreenWindowsOnly:YES
                                                 completionHandler:^(SCShareableContent * _Nullable content, NSError * _Nullable error) {
        if (error == nil && content != nil) {
            for (SCDisplay *d in content.displays) {
                if (d.displayID == displayID) {
                    target = RAT_RETAIN(d);
                    break;
                }
            }
        }
        dispatch_semaphore_signal(sem);
    }];
    BOOL okWait = (dispatch_semaphore_wait(sem, dispatch_time(DISPATCH_TIME_NOW, (int64_t)(2 * NSEC_PER_SEC))) == 0);
    RAT_RELEASE(sem);
    if (!okWait || target == nil) {
        RAT_RELEASE(target);
        return nil;
    }

    SCStreamConfiguration *cfg = [[SCStreamConfiguration alloc] init];
    cfg.width = (size_t)target.width;
    cfg.height = (size_t)target.height;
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

    __block BOOL started = NO;
    dispatch_semaphore_t startSem = dispatch_semaphore_create(0);
    [sess.stream startCaptureWithCompletionHandler:^(NSError * _Nullable error) {
        started = (error == nil);
        dispatch_semaphore_signal(startSem);
    }];
    BOOL startWaitOK = (dispatch_semaphore_wait(startSem, dispatch_time(DISPATCH_TIME_NOW, (int64_t)(2 * NSEC_PER_SEC))) == 0);
    RAT_RELEASE(startSem);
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
                    g_sck_sessions[key] = created;
                    sess = created; // 接管 +1 所有权
                    pthread_mutex_unlock(&g_sck_mu);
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
