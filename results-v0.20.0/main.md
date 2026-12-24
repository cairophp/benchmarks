# Cairo main at 7b7a563 against the other servers: cloud VM, 2026-12-24

The run that the charts on Cairo's landing page come from: the code of
v0.20.0 in the night before its release (23:57 to 00:34 UTC), eight hours
before the run of [results.md](results.md), on the same VM and with the
same servers, pages and settings, which that file describes. Three rounds
for every row. No request failed in any cell.

- `cairo-b`: main at 7b7a563, built on this machine as a static musl binary
  with a smaller PHP 8.6.0 than the release has. That PHP was compiled with
  a profile made on this machine, and the Laravel and Symfony apps of this
  run were among the pages the profile was trained on. The release's
  profile is trained on Cairo's own pages only: in the alternating rounds
  of results.md the released binary is 3 to 6% behind this build on
  Symfony's pages, and within the noise of the machine on the others.
- The machine was faster in that night than in the morning: most rows are
  10 to 30% above their row in results.md. With the JIT on, the first two
  servers of every page are the same in both runs. Compare rows inside one
  table only.
- `@jit`, `@jitoff` and `@if16` mean what they mean in results.md, and the
  columns are the same.
- One Cairo round of each Laravel page fell into a slow minute of the
  machine: it is the lowest round of those rows.

## Plain PHP pages

```
hello
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
swoole@jit            246774     [235735..274016]    0.26     0.69      8.0     39    0  1.99   0.1 3
swoole                232151     [227067..252876]    0.31     0.76      8.6     38    0  1.99   0.1 3
cairo-b                75353       [73836..76902]    0.81     2.50     25.5     70    0  1.92   0.1 3
cairo-b@jitoff         74168       [72220..75619]    0.82     2.51     25.7     68    0  1.91   0.1 3
reactphp@jit           63978       [61610..65133]    0.98     2.10     30.7     37    0  1.97   0.1 3
reactphp               48594       [47023..49959]    1.31     2.49     41.1     33    0  2.00   0.1 3
amp@jit                26814       [26633..27557]    2.96     7.70     74.5     42    0  2.00   0.1 3
amp                    20310       [19190..20532]    3.81    14.29     98.4     38    0  2.00   0.3 3
fpm@jit                16244       [15389..16998]    3.73     7.54    122.5     61    0  1.99   0.1 3
fpm                    15745       [15595..15794]    3.83     9.23    126.4     60    0  1.99   0.1 3
frankenphp             15717       [15652..15888]    3.98     9.66     88.5    131    0  1.39   0.1 3
frankenphp@jit         15569       [14930..16535]    4.03     9.70     89.1    135    0  1.38   0.2 3
roadrunner@jit         10505       [10126..11305]    5.78    16.83    184.4    715    0  1.94   0.1 3
roadrunner              9437         [9128..9681]    6.55    16.13    206.4    615    0  1.94   0.1 3

mysql
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
swoole                 52776       [44282..53414]    1.23     6.18     28.0     40    0  1.47   0.0 3
swoole@jit             52182       [51473..54878]    1.27     3.21     27.6     42    0  1.44   0.0 3
cairo-b                50822       [49286..51213]    1.18     6.51     36.8     74    0  1.86   0.1 3
cairo-b@jitoff         47824       [47115..48614]    1.24     5.17     39.2     70    0  1.87   0.1 3
reactphp@jit           20750       [16892..21156]    2.81     6.82     96.1     50    0  1.99   0.1 3
reactphp               15267       [14160..15296]    3.66     9.81    130.9     46    0  2.00   0.2 3
frankenphp@jit         11312       [10574..11757]    5.61    12.07    110.5    136    0  1.25   0.1 3
frankenphp             10837       [10817..11452]    5.81    12.65    115.9    134    0  1.26   0.1 3
fpm@jit                 9524         [8584..9651]    6.51    10.63    209.1     63    0  1.99   0.2 3
fpm                     9261         [9183..9615]    6.75    10.60    215.3     61    0  1.99   0.1 3
roadrunner@jit          8423         [8236..9037]    7.47    16.47    234.0    728    0  1.97   0.1 3
roadrunner              7146         [6522..8099]    8.77    18.93    275.8    628    0  1.97   0.1 3
amp@jit                 6957         [6128..7023]    9.10    13.47    287.1     47    0  2.00   0.1 3
amp                     5763         [5461..5977]   10.97    19.04    346.9     40    0  2.00   0.2 3
```

## Laravel

```
hello
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
cairo-b-fibers          3692         [2924..3745]    8.28    12.84    536.6    199    0  1.98   0.2 3
cairo-b-fibers@jitoff      3470         [3127..3475]    8.98    13.65    575.2    181    0  2.00   0.2 3
reactphp@jit            1992         [1741..2052]   14.48    67.30   1003.5    278    0  2.00   0.1 3
frankenphp@jit          1758         [1740..1807]   18.10    25.73   1102.9    192    0  1.94   0.1 3
swoole@jit              1674         [1513..1684]   17.42    89.87   1192.6    184    0  2.00   0.1 3
swoole                  1670         [1604..1680]   17.05    91.17   1193.2    173    0  2.00   0.1 3
reactphp                1633         [1500..1693]   20.52    73.05   1224.3    256    0  2.00   0.1 3
frankenphp              1560         [1541..1716]   20.14    28.84   1243.7    169    0  1.94   0.2 3
roadrunner              1090         [1060..1101]   22.98   225.94   1808.1    187    0  1.97   0.1 3
roadrunner@jit           975           [960..976]   21.69   347.92   2025.5    226    0  1.97   0.1 3

users
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
cairo-b-fibers@jitoff      1486         [1399..1506]   21.79    26.12   1345.2    196    0  2.00   0.1 3
cairo-b-fibers          1411         [1096..1437]   22.69    31.43   1414.8    213    0  2.00   0.1 3
swoole                   988           [895..997]   30.18   116.11   2022.8    181    0  2.00   0.1 3
reactphp@jit             978          [967..1067]   32.29    98.97   2044.9    313    0  2.00   0.1 3
swoole@jit               965           [956..989]   29.97   115.18   2069.7    196    0  2.00   0.0 3
frankenphp@jit           929           [848..939]   34.34    42.40   2120.6    197    0  1.97   0.2 3
reactphp                 902          [896..1010]   32.58   109.59   2214.7    288    0  2.00   0.2 3
frankenphp               897           [871..924]   35.53    43.72   2198.1    173    0  1.97   0.1 3
roadrunner               738           [736..739]   35.49   266.48   2680.5    196    0  1.98   0.1 3
roadrunner@jit           710           [704..723]   33.10   383.05   2792.7    201    0  1.98   0.0 3
```

## Symfony

```
hello
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
swoole@jit             28968       [27278..30145]    1.11     2.05     69.0     60    0  2.00   0.1 3
cairo-b-fibers@if16     28762       [24951..28781]    1.07     3.81     66.9     88    0  1.92   0.2 3
cairo-b-fibers         28097       [23922..29552]    0.97     4.48     69.8     87    0  1.96   0.3 3
swoole                 19263       [18314..20086]    1.78     2.86    103.7     54    0  2.00   0.1 3
cairo-b-fibers@jitoff     16201       [15588..16868]    1.53     4.76    108.7     79    0  1.79   0.2 3
frankenphp@jit          9413         [8865..9912]    3.29     8.48    167.5    101    0  1.58   0.2 3
frankenphp              9122         [9116..9516]    3.34     8.62    175.5     98    0  1.65   0.2 3
roadrunner@jit          4178         [4133..4561]    7.51    10.18    416.9    127    0  1.75   0.1 3
roadrunner              3969         [3868..4380]    7.88    10.97    440.0    111    0  1.75   0.2 3

posts
server                 req/s           [min..max]     p50      p99   us/req    MiB  err  cpus steal n
cairo-b-fibers@if16      9582        [8697..10089]    3.17     7.38    198.7     90    0  1.96   0.1 3
cairo-b-fibers          9260         [7627..9292]    3.56     5.60    211.3     90    0  1.96   0.2 3
cairo-b-fibers@jitoff      7572         [7517..7593]    4.26     6.86    259.3     83    0  1.97   0.1 3
swoole@jit              6641         [6639..6746]    4.75     8.50    301.1     63    0  2.00   0.1 3
swoole                  6117         [5392..6466]    5.42     8.17    326.9     57    0  2.00   0.1 3
frankenphp@jit          4137         [4041..4511]    7.82    14.71    458.3    104    0  1.90   0.2 3
frankenphp              3936         [3854..4062]    7.99    16.92    462.4    100    0  1.85   0.1 3
roadrunner@jit          2653         [2604..2714]   11.64    16.41    668.8    133    0  1.77   0.1 3
roadrunner              2504         [2426..2511]   12.36    17.24    726.7    116    0  1.81   0.1 3
```
