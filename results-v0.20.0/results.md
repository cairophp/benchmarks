# Cairo v0.20.0 against the other servers: cloud VM, 2026-12-24

The run behind "Results (2026-12-24, Cairo v0.20.0)" in the README. Machine:
a cloud VM (KVM, 4 vCPUs of a Xeon at 2.3 GHz, 15 GB, kernel 6.18). The
server has CPUs 0 and 1; wrk (`-t2`), MariaDB and everything else have CPUs
2 and 3. A cell is 2 s of warm-up and 8 s measured; a row is the median of
its rounds (`n`), and the order of the servers is turned around each round.
No request failed in any cell (`err`).

- `cairo-r`: the release's `cairo-linux-amd64` of v0.20.0 (PHP 8.6.1, static
  musl), on the host, at its defaults. `cairo-b`: the same code (main
  7b7a563) built on this machine the day before with a smaller PHP 8.6.0,
  measured beside the release as a control.
- The others run in containers with host networking on the same two CPUs:
  PHP 8.6.0 for nginx 1.29 + FPM, FrankenPHP 1.14.1, RoadRunner 2025.1.15,
  ReactPHP and Amp; Swoole 6.3.1 on PHP 8.5.14.
- Every server has the same php.ini (opcache on, JIT off). A row marked
  `@jit` adds Cairo's shipped defaults: `opcache.jit = 1054`,
  `opcache.jit_buffer_size = 64M`, `mysqlnd.collect_statistics = 0`. Cairo
  sets those by itself; `@jitoff` is Cairo with the JIT off.
- `@if16`: 16 requests in flight a thread (the default here is 8).
- Plain pages (`plain`): 64 connections; 40 workers for FPM, FrankenPHP and
  RoadRunner, 2 threads or processes for Cairo, Swoole, ReactPHP and Amp.
- Laravel 13.46 through Octane 2.27 and Symfony 8.2: 32 connections, 2
  threads or workers for every server (ReactPHP: 40 processes).

Columns: requests a second (median, then the lowest and highest round),
latency in ms (median and 99th percentile), CPU for a request in µs, memory
(PSS, MiB), failed requests, CPUs the server used, steal in %, rounds.

The machine's speed drifted during the run: "Symfony again" measures the
release beside the control alone, half an hour after the first table, and
both are slower there. Compare rows inside one table only. The 99th
percentile moves more than that from round to round: "Plain PHP pages
again" has five more rounds of the release, the control and Swoole, taken
right after the others, and the raw file has each round.

## Symfony

```
hello
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
cairo-b-fibers         26361       [23561..27806]    0.98     5.55     74.2     88    0  1.96   0.1 3
cairo-r-fibers@if16     25588       [24199..25945]    1.20     4.01     74.9    108    0  1.92   0.1 3
swoole@jit             25143       [19940..25601]    1.23     4.47     78.1     60    0  1.98   0.1 3
cairo-r-fibers         23120       [22210..25716]    1.19     5.03     84.4    108    0  1.95   0.1 3
swoole                 16805       [16412..17908]    1.81     4.00    118.9     54    0  2.00   0.2 3
cairo-r-fibers@jitoff     14150       [12289..15225]    1.97     5.12    128.8     99    0  1.82   0.1 3
frankenphp@jit          8596         [8220..9392]    3.56     9.50    192.5    101    0  1.64   0.2 3
frankenphp              8132         [7976..8822]    3.74     9.63    209.6     97    0  1.70   0.2 3
roadrunner@jit          3798         [3398..3996]    8.58    11.33    427.9    126    0  1.65   0.1 3
roadrunner              3479         [3267..3720]    9.06    12.61    493.8    111    0  1.72   0.2 3

posts
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
cairo-r-fibers@if16      8039         [7555..8176]    3.57     8.44    244.9    110    0  1.97   0.1 3
cairo-b-fibers          7846         [6454..8357]    3.91     6.98    250.7     89    0  1.97   0.1 3
cairo-r-fibers          7132         [6835..7225]    4.24     7.88    276.6    110    0  1.97   0.1 3
cairo-r-fibers@jitoff      6243         [5195..6405]    4.92     8.74    316.9    103    0  1.98   0.1 3
swoole@jit              5136         [4864..5398]    6.33    10.39    389.4     64    0  2.00   0.3 3
swoole                  4813         [4496..5522]    6.48    10.80    415.6     57    0  2.00   0.3 3
frankenphp@jit          3677         [3644..4143]    8.42    15.48    518.4    104    0  1.91   0.2 3
frankenphp              3375         [2950..3388]    9.32    16.72    567.9     99    0  1.90   0.2 3
roadrunner@jit          2230         [2170..2247]   13.95    19.45    759.0    132    0  1.69   0.1 3
roadrunner              1925         [1859..2226]   16.19    22.82    900.6    116    0  1.73   0.1 3
```

## Laravel

```
hello
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
cairo-b-fibers          2944         [2915..3118]   11.05    16.29    676.7    191    0  2.00   0.1 3
cairo-r-fibers          2795         [2662..2905]   11.67    16.42    714.7    209    0  2.00   0.1 3
cairo-r-fibers@jitoff      2440         [2421..2446]   13.31    17.26    820.4    192    0  2.00   0.1 3
reactphp@jit            1620         [1438..1868]   21.67    64.71   1234.9    284    0  2.00   0.1 3
frankenphp@jit          1566         [1531..1589]   20.11    29.43   1235.1    192    0  1.94   0.1 3
reactphp                1516         [1441..1589]   23.44    70.73   1319.7    263    0  2.00   0.1 3
swoole                  1482         [1322..1486]   18.84   112.61   1345.1    173    0  2.00   0.1 3
swoole@jit              1420         [1234..1430]   21.47   115.97   1407.6    188    0  2.00   0.2 3
frankenphp              1329         [1326..1505]   23.98    32.79   1460.7    170    0  1.94   0.1 3
roadrunner               829           [827..871]   30.75   281.12   2364.0    186    0  1.96   0.1 3
roadrunner@jit           764           [750..774]   27.81   451.29   2567.8    226    0  1.96   0.1 3

users
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
cairo-r-fibers          1371         [1223..1507]   23.82    30.05   1458.2    225    0  2.00   0.0 3
cairo-b-fibers          1199         [1177..1328]   27.14    31.96   1668.4    205    0  2.00   0.1 3
cairo-r-fibers@jitoff      1121         [1069..1283]   28.99    34.39   1783.4    204    0  2.00   0.1 3
reactphp                 883           [790..905]   32.78   108.36   2265.4    290    0  2.00   0.1 3
swoole                   830           [695..857]   33.69   164.71   2405.0    182    0  2.00   0.1 3
reactphp@jit             820           [803..866]   33.89   124.47   2439.5    313    0  2.00   0.1 3
frankenphp@jit           787           [778..795]   40.41    51.46   2501.1    196    0  1.97   0.1 3
frankenphp               768           [745..802]   41.36    53.85   2568.1    172    0  1.97   0.1 3
swoole@jit               731           [723..799]   43.11   167.79   2731.7    196    0  2.00   0.1 3
roadrunner@jit           584           [573..608]   42.49   244.61   3386.8    209    0  1.97   0.1 3
roadrunner               580           [577..599]   47.69   327.22   3401.3    196    0  1.97   0.1 3
```

## Plain PHP pages

```
hello
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
swoole                204492     [194897..215446]    0.27     0.77      9.6     37    0  2.00   0.0 3
swoole@jit            202363     [186885..220925]    0.33     0.86      9.8     39    0  1.99   0.1 3
cairo-r                68444       [63075..69023]    0.88     2.82     28.0     90    0  1.92   0.2 3
cairo-b                66372       [59818..67078]    0.91     2.88     28.8     70    0  1.90   0.2 3
cairo-r@jitoff         64567       [60450..68832]    0.94     2.81     29.7     88    0  1.92   0.1 3
reactphp@jit           54225       [52926..59025]    1.11     2.12     36.2     36    0  1.97   0.1 3
reactphp               44851       [43418..47032]    1.39     2.44     44.5     33    0  2.00   0.2 3
amp@jit                23984       [22976..24511]    3.04    11.54     83.3     41    0  2.00   0.1 3
amp                    17083       [16096..19509]    4.66    19.18    117.1     37    0  2.00   0.1 3
fpm@jit                13504       [13285..14426]    4.48     9.92    147.4     61    0  1.99   0.1 3
fpm                    13377       [10890..13873]    4.47    12.86    148.8     59    0  1.99   0.1 3
frankenphp@jit         13348       [13276..13716]    4.70    11.53    104.6    134    0  1.40   0.2 3
frankenphp             13054       [13012..14352]    4.78    12.11    107.4    131    0  1.40   0.1 3
roadrunner              7581         [4838..7647]    8.11    20.22    259.1    613    0  1.96   0.1 3
roadrunner@jit          6619         [6156..7153]    9.11    28.42    296.5    714    0  1.96   0.2 3

mysql
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
swoole@jit             44770       [41203..44982]    1.53     6.04     33.5     42    0  1.51   0.1 3
cairo-b                39451       [38929..42001]    1.49    11.08     45.7     74    0  1.80   0.1 3
cairo-r                38765       [38709..39468]    1.52    32.89     45.9     94    0  1.78   0.2 3
swoole                 38731       [38545..38785]    1.90     5.59     37.3     40    0  1.44   0.1 3
cairo-r@jitoff         37166       [35957..42372]    1.55    16.37     48.5     91    0  1.81   0.2 3
reactphp@jit           17142        [9828..17514]    3.29     9.44    116.0     50    0  1.99   0.1 3
reactphp               11610        [8785..13784]    4.86    12.60    172.0     45    0  2.00   0.2 3
frankenphp              8690         [7917..9360]    7.16    16.70    143.9    134    0  1.25   0.1 3
frankenphp@jit          8305         [7850..9013]    7.53    16.78    145.4    137    0  1.22   0.2 3
fpm@jit                 8009         [7535..8416]    7.75    12.56    249.0     62    0  2.00   0.1 3
fpm                     7380         [7165..8065]    8.52    12.97    270.4     61    0  1.99   0.1 3
roadrunner@jit          6215         [5237..6233]   10.18    21.80    315.9    716    0  1.97   0.2 3
amp@jit                 6170         [5969..6242]   10.25    16.38    323.9     46    0  2.00   0.1 3
roadrunner              5344         [4558..6868]   11.83    25.38    370.1    614    0  1.98   0.1 3
amp                     4879         [4004..5581]   13.19    20.05    409.7     39    0  2.00   0.1 3
```

## Symfony again: the release beside the control, 6 alternating rounds

```
hello
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
cairo-b-fibers         22628       [21581..23957]    1.14     5.68     86.5     88    0  1.96   0.1 6
cairo-r-fibers         21923       [20032..23730]    1.17     5.81     89.5    107    0  1.96   0.1 6

posts
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
cairo-b-fibers          6562         [6348..7575]    4.92     7.86    300.3     90    0  1.97   0.1 6
cairo-r-fibers          6172         [6000..6916]    5.17     8.62    319.3    109    0  1.97   0.1 6
```

## Plain PHP pages again: five rounds of the release, the control and Swoole

```
hello
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
swoole@jit            226329     [189835..237944]    0.33     0.82      8.8     39    0  1.99   0.0 5
cairo-b                66315       [65119..69587]    0.91     2.83     28.6     70    0  1.91   0.1 5
cairo-r                64630       [60680..67162]    0.93     2.91     29.3     90    0  1.90   0.1 5

mysql
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
swoole@jit             41169       [37689..47439]    1.61     8.90     35.1     41    0  1.44   0.1 5
cairo-r                39203       [37188..40581]    1.51    15.48     46.5     94    0  1.81   0.1 5
cairo-b                39159       [37225..44323]    1.49    22.69     45.0     74    0  1.80   0.2 5
```
